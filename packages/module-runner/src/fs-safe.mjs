/**
 * Symlink-safe filesystem utilities and FIPS 180-4 SHA-256 helpers.
 *
 * All staged artifact, receipt, checkpoint, and ledger writes use O_NOFOLLOW
 * and verify that neither the target nor any created parent directory is a
 * symbolic link.
 */
import crypto from "node:crypto";
import fs from "node:fs";
import fsp from "node:fs/promises";
import path from "node:path";

const { constants } = fs;
const O_NOFOLLOW = constants.O_NOFOLLOW ?? 0;

/** Compute lowercase FIPS 180-4 SHA-256 hex digest of bytes or UTF-8 string. */
export function sha256Hex(data) {
  const buf = typeof data === "string" ? Buffer.from(data, "utf8") : Buffer.from(data);
  return crypto.createHash("sha256").update(buf).digest("hex");
}

/**
 * Deterministic canonical JSON serialization with recursively sorted object keys.
 */
export function canonicalJson(value) {
  if (value === null || typeof value !== "object") {
    return JSON.stringify(value);
  }
  if (typeof value === "bigint") {
    return JSON.stringify(value.toString());
  }
  if (Array.isArray(value)) {
    return `[${value.map((item) => (item === undefined ? "null" : canonicalJson(item))).join(",")}]`;
  }
  const keys = Object.keys(value)
    .filter((k) => value[k] !== undefined)
    .sort();
  return `{${keys.map((k) => `${JSON.stringify(k)}:${canonicalJson(value[k])}`).join(",")}}`;
}

/** SHA-256 of canonical JSON representation of a value. */
export function canonicalDigest(value) {
  return sha256Hex(canonicalJson(value));
}

/**
 * Verify that `targetPath` does not traverse any symbolic link inside `boundaryRoot`
 * (when provided), and that the final path component itself is not a symlink.
 */
export async function assertNoSymlinkPath(targetPath, boundaryRoot = null) {
  const resolvedTarget = path.resolve(targetPath);
  if (boundaryRoot !== null) {
    const resolvedRoot = path.resolve(boundaryRoot);
    const rel = path.relative(resolvedRoot, resolvedTarget);
    if (rel.startsWith("..") || path.isAbsolute(rel)) {
      const err = new Error(`Path escapes allowed root directory: ${targetPath}`);
      err.code = "PATH_ESCAPE_REFUSED";
      throw err;
    }
    const segments = rel ? rel.split(path.sep) : [];
    let current = resolvedRoot;
    for (const seg of segments) {
      current = path.join(current, seg);
      try {
        const st = await fsp.lstat(current);
        if (st.isSymbolicLink()) {
          const err = new Error(`Refusing to traverse symbolic link: ${current}`);
          err.code = "SYMLINK_REFUSED";
          throw err;
        }
      } catch (e) {
        if (e && e.code === "ENOENT") {
          break;
        }
        throw e;
      }
    }
  } else {
    try {
      const st = await fsp.lstat(resolvedTarget);
      if (st.isSymbolicLink()) {
        const err = new Error(`Refusing symbolic link target: ${resolvedTarget}`);
        err.code = "SYMLINK_REFUSED";
        throw err;
      }
    } catch (e) {
      if (!e || e.code !== "ENOENT") throw e;
    }
  }
}

/**
 * Create a directory tree while refusing to traverse any symlink component
 * inside `boundaryRoot` (if given) or at the target path itself.
 */
export async function ensureDirNoFollow(dirPath, boundaryRoot = null, mode = 0o700) {
  const resolved = path.resolve(dirPath);
  await assertNoSymlinkPath(resolved, boundaryRoot);
  await fsp.mkdir(resolved, { recursive: true, mode });
  const st = await fsp.lstat(resolved);
  if (st.isSymbolicLink() || !st.isDirectory()) {
    const err = new Error(`Target is not a real directory: ${resolved}`);
    err.code = "SYMLINK_REFUSED";
    throw err;
  }
  return resolved;
}

/**
 * Read a file strictly without following a symlink at the target path (O_NOFOLLOW).
 */
export async function readFileNoFollow(filePath, encoding = null, boundaryRoot = null) {
  const resolved = path.resolve(filePath);
  await assertNoSymlinkPath(resolved, boundaryRoot);
  let fh;
  try {
    fh = await fsp.open(resolved, constants.O_RDONLY | O_NOFOLLOW);
    const st = await fh.stat();
    if (!st.isFile()) {
      const err = new Error(`Target is not a regular file: ${resolved}`);
      err.code = "NOT_REGULAR_FILE";
      throw err;
    }
    const buf = await fh.readFile();
    return encoding ? buf.toString(encoding) : new Uint8Array(buf.buffer, buf.byteOffset, buf.byteLength);
  } catch (err) {
    if (err && (err.code === "ELOOP" || err.code === "SYMLINK_REFUSED")) {
      const e = new Error(`Refusing to read symbolic link: ${resolved}`, { cause: err });
      e.code = "SYMLINK_REFUSED";
      throw e;
    }
    throw err;
  } finally {
    await fh?.close();
  }
}

/**
 * Atomically write bytes to `filePath` using O_NOFOLLOW + O_EXCL staging temp file
 * and fsync before commit. Refuses symlinks at the target or within boundaryRoot.
 *
 * When `contentAddressed` is true and target already exists with identical SHA-256,
 * returns without overwriting; if existing bytes differ, throws CONTENT_HASH_COLLISION.
 */
export async function writeFileNoFollow(filePath, data, options = {}) {
  const {
    overwrite = true,
    contentAddressed = false,
    mode = 0o600,
    boundaryRoot = null,
  } = options;
  const resolved = path.resolve(filePath);
  const dir = path.dirname(resolved);
  await ensureDirNoFollow(dir, boundaryRoot);
  await assertNoSymlinkPath(resolved, boundaryRoot);

  const bytes = typeof data === "string" ? Buffer.from(data, "utf8") : Buffer.from(data);
  const digest = sha256Hex(bytes);

  // Check if target already exists
  let exists = false;
  try {
    const st = await fsp.lstat(resolved);
    if (st.isSymbolicLink()) {
      const err = new Error(`Refusing to overwrite symbolic link: ${resolved}`);
      err.code = "SYMLINK_REFUSED";
      throw err;
    }
    if (!st.isFile()) {
      const err = new Error(`Target exists and is not a regular file: ${resolved}`);
      err.code = "NOT_REGULAR_FILE";
      throw err;
    }
    exists = true;
  } catch (err) {
    if (!err || err.code !== "ENOENT") throw err;
  }

  if (exists && contentAddressed) {
    const existing = await readFileNoFollow(resolved, null, boundaryRoot);
    const existingDigest = sha256Hex(existing);
    if (existingDigest === digest) {
      return { path: resolved, sha256: digest, byteLength: bytes.byteLength, reused: true };
    }
    const err = new Error(
      `Content-addressed shard mismatch at ${resolved}: expected ${digest}, found ${existingDigest}`,
    );
    err.code = "CONTENT_HASH_COLLISION";
    throw err;
  }

  if (exists && !overwrite) {
    const err = new Error(`Refusing to overwrite existing file: ${resolved}`);
    err.code = "EEXIST";
    throw err;
  }

  const tmpName = `.tmp-${process.pid}-${crypto.randomBytes(8).toString("hex")}`;
  const tmpPath = path.join(dir, tmpName);
  let fh;
  try {
    fh = await fsp.open(
      tmpPath,
      constants.O_WRONLY | constants.O_CREAT | constants.O_EXCL | O_NOFOLLOW,
      mode,
    );
    await fh.writeFile(bytes);
    await fh.sync();
    await fh.close();
    fh = null;

    // Re-verify target is still not a symlink immediately before rename/link
    await assertNoSymlinkPath(resolved, boundaryRoot);
    if (!overwrite || contentAddressed) {
      try {
        await fsp.link(tmpPath, resolved);
      } catch (linkErr) {
        if (linkErr && linkErr.code === "EEXIST" && contentAddressed) {
          const existing = await readFileNoFollow(resolved, null, boundaryRoot);
          if (sha256Hex(existing) === digest) {
            await fsp.unlink(tmpPath).catch(() => {});
            return { path: resolved, sha256: digest, byteLength: bytes.byteLength, reused: true };
          }
        }
        throw linkErr;
      }
      await fsp.unlink(tmpPath).catch(() => {});
    } else {
      await fsp.rename(tmpPath, resolved);
    }
    return { path: resolved, sha256: digest, byteLength: bytes.byteLength, reused: false };
  } catch (err) {
    if (fh) await fh.close().catch(() => {});
    await fsp.unlink(tmpPath).catch(() => {});
    throw err;
  }
}

/** Atomically write formatted JSON with O_NOFOLLOW. */
export async function writeJsonNoFollow(filePath, obj, options = {}) {
  const text = `${JSON.stringify(obj, null, 2)}\n`;
  return writeFileNoFollow(filePath, text, options);
}
