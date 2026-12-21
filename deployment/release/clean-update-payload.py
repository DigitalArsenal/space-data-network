#!/usr/bin/env python3
"""The update payload's bundle: the release archive without macOS ._ metadata
entries and without trust/ (a node keeps its own trust roots), every entry owned
by root and a symlink's mode 0777, as the 1.2.15 payload was. Every other entry
keeps its bytes, mode and times.

For full bundles (carrying runtime/), an empty runtime/wasmedge directory is
preserved if absent so static-WasmEdge payloads can upgrade existing installs
whose apply.go amputation guard checks every immediate child of runtime/.

    clean-update-payload.py <release archive .tar.gz> <out .tar.gz>
"""
import os
import sys
import tarfile

src, out = sys.argv[1], sys.argv[2]
kept = dropped = 0
runtime_prefix = None
runtime_mtime = 0
has_wasmedge = False
added_wasmedge = False
with tarfile.open(src, 'r:gz') as tin, tarfile.open(out, 'w:gz', format=tin.format) as tout:
    for member in tin:
        norm = member.name[2:] if member.name.startswith('./') else member.name
        parts = [p for p in norm.split('/') if p]
        if os.path.basename(norm).startswith('._') or (len(parts) >= 2 and parts[1] == 'trust'):
            dropped += 1
            continue
        if len(parts) >= 2 and parts[1] == 'runtime':
            runtime_prefix = f'{parts[0]}/runtime'
            if len(parts) == 2:
                runtime_mtime = member.mtime
            elif len(parts) >= 3 and parts[2] == 'wasmedge':
                has_wasmedge = True
        elif len(parts) >= 1 and parts[0] == 'runtime':
            runtime_prefix = 'runtime'
            if len(parts) == 1:
                runtime_mtime = member.mtime
            elif len(parts) >= 2 and parts[1] == 'wasmedge':
                has_wasmedge = True
        member.uid = member.gid = 0
        member.uname = member.gname = ''
        if member.issym():
            member.mode = 0o777
        tout.addfile(member, tin.extractfile(member) if member.isfile() else None)
        kept += 1
    if runtime_prefix and not has_wasmedge:
        wasmedge = tarfile.TarInfo(f'{runtime_prefix}/wasmedge')
        wasmedge.type = tarfile.DIRTYPE
        wasmedge.mode = 0o755
        wasmedge.uid = wasmedge.gid = 0
        wasmedge.uname = wasmedge.gname = ''
        wasmedge.mtime = runtime_mtime
        tout.addfile(wasmedge)
        kept += 1
        added_wasmedge = True
note = ', added empty runtime/wasmedge' if added_wasmedge else ''
print(f'{out}: kept {kept} entries, dropped {dropped}{note}')
