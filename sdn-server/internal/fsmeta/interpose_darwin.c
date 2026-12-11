//go:build darwin
// +build darwin

#if defined(__APPLE__)

#include "meta_lock.h"

#include <dlfcn.h>
#include <errno.h>
#include <fcntl.h>
#include <pthread.h>
#include <stdarg.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>

#define SDN_INTERPOSE(repl, orig) \
	__attribute__((used)) static const struct { \
		const void *replacement; \
		const void *replacee; \
	} _sdn_interpose_##orig __attribute__((section("__DATA,__interpose"))) = { \
		(const void *)(repl), (const void *)(orig)}

static int (*sdn_real_rename)(const char *, const char *);
static int (*sdn_real_renameat)(int, const char *, int, const char *);
static int (*sdn_real_unlink)(const char *);
static int (*sdn_real_unlinkat)(int, const char *, int);
static int (*sdn_real_mkdir)(const char *, mode_t);
static int (*sdn_real_mkdirat)(int, const char *, mode_t);
static int (*sdn_real_rmdir)(const char *);
static int (*sdn_real_link)(const char *, const char *);
static int (*sdn_real_symlink)(const char *, const char *);
static int (*sdn_real_open)(const char *, int, ...);
static int (*sdn_real_openat)(int, const char *, int, ...);

static int sdn_meta_creating(int flags) {
	return (flags & (O_CREAT | O_TRUNC)) != 0;
}

static int sdn_gate_begin(void) {
	if (sdn_meta_enter() == 0) {
		return 0;
	}
	return -1;
}

int sdn_meta_rename(const char *old, const char *new) {
	if (sdn_gate_begin() != 0) {
		return -1;
	}
	int rc = sdn_real_rename(old, new);
	int err = errno;
	sdn_meta_leave();
	errno = err;
	return rc;
}

int sdn_meta_renameat(int fromfd, const char *old, int tofd, const char *new) {
	if (sdn_gate_begin() != 0) {
		return -1;
	}
	int rc = sdn_real_renameat(fromfd, old, tofd, new);
	int err = errno;
	sdn_meta_leave();
	errno = err;
	return rc;
}

int sdn_meta_unlink(const char *path) {
	if (sdn_gate_begin() != 0) {
		return -1;
	}
	int rc = sdn_real_unlink(path);
	int err = errno;
	sdn_meta_leave();
	errno = err;
	return rc;
}

int sdn_meta_unlinkat(int fd, const char *path, int flag) {
	if (sdn_gate_begin() != 0) {
		return -1;
	}
	int rc = sdn_real_unlinkat(fd, path, flag);
	int err = errno;
	sdn_meta_leave();
	errno = err;
	return rc;
}

int sdn_meta_mkdir(const char *path, mode_t mode) {
	if (sdn_gate_begin() != 0) {
		return -1;
	}
	int rc = sdn_real_mkdir(path, mode);
	int err = errno;
	sdn_meta_leave();
	errno = err;
	return rc;
}

int sdn_meta_mkdirat(int fd, const char *path, mode_t mode) {
	if (sdn_gate_begin() != 0) {
		return -1;
	}
	int rc = sdn_real_mkdirat(fd, path, mode);
	int err = errno;
	sdn_meta_leave();
	errno = err;
	return rc;
}

int sdn_meta_rmdir(const char *path) {
	if (sdn_gate_begin() != 0) {
		return -1;
	}
	int rc = sdn_real_rmdir(path);
	int err = errno;
	sdn_meta_leave();
	errno = err;
	return rc;
}

int sdn_meta_link(const char *old, const char *new) {
	if (sdn_gate_begin() != 0) {
		return -1;
	}
	int rc = sdn_real_link(old, new);
	int err = errno;
	sdn_meta_leave();
	errno = err;
	return rc;
}

int sdn_meta_symlink(const char *old, const char *new) {
	if (sdn_gate_begin() != 0) {
		return -1;
	}
	int rc = sdn_real_symlink(old, new);
	int err = errno;
	sdn_meta_leave();
	errno = err;
	return rc;
}

int sdn_meta_open(const char *path, int flags, ...) {
	mode_t mode = 0;
	if (flags & O_CREAT) {
		va_list ap;
		va_start(ap, flags);
		mode = (mode_t)va_arg(ap, int);
		va_end(ap);
	}
	int gate = sdn_meta_creating(flags);
	if (gate && sdn_gate_begin() != 0) {
		return -1;
	}
	int fd = (flags & O_CREAT) ? sdn_real_open(path, flags, mode) : sdn_real_open(path, flags);
	int err = errno;
	if (gate) {
		sdn_meta_leave();
	}
	errno = err;
	return fd;
}

int sdn_meta_openat(int fd, const char *path, int flags, ...) {
	mode_t mode = 0;
	if (flags & O_CREAT) {
		va_list ap;
		va_start(ap, flags);
		mode = (mode_t)va_arg(ap, int);
		va_end(ap);
	}
	int gate = sdn_meta_creating(flags);
	if (gate && sdn_gate_begin() != 0) {
		return -1;
	}
	int out = (flags & O_CREAT) ? sdn_real_openat(fd, path, flags, mode) : sdn_real_openat(fd, path, flags);
	int err = errno;
	if (gate) {
		sdn_meta_leave();
	}
	errno = err;
	return out;
}

SDN_INTERPOSE(sdn_meta_rename, rename);
SDN_INTERPOSE(sdn_meta_renameat, renameat);
SDN_INTERPOSE(sdn_meta_unlink, unlink);
SDN_INTERPOSE(sdn_meta_unlinkat, unlinkat);
SDN_INTERPOSE(sdn_meta_mkdir, mkdir);
SDN_INTERPOSE(sdn_meta_mkdirat, mkdirat);
SDN_INTERPOSE(sdn_meta_rmdir, rmdir);
SDN_INTERPOSE(sdn_meta_link, link);
SDN_INTERPOSE(sdn_meta_symlink, symlink);
SDN_INTERPOSE(sdn_meta_open, open);
SDN_INTERPOSE(sdn_meta_openat, openat);

static int sdn_meta_env_disabled(void) {
	const char *raw = getenv("SDN_FS_METADATA_GATE");
	if (raw == NULL) {
		return 0;
	}
	return strcmp(raw, "0") == 0 || strcmp(raw, "false") == 0 || strcmp(raw, "off") == 0;
}

static int sdn_meta_env_seconds(const char *name, int fallback) {
	const char *raw = getenv(name);
	if (raw == NULL || raw[0] == '\0') {
		return fallback;
	}
	int seconds = atoi(raw);
	if (seconds <= 0) {
		return fallback;
	}
	return seconds;
}

__attribute__((constructor)) static void sdn_meta_install(void) {
	sdn_real_rename = dlsym(RTLD_NEXT, "rename");
	sdn_real_renameat = dlsym(RTLD_NEXT, "renameat");
	sdn_real_unlink = dlsym(RTLD_NEXT, "unlink");
	sdn_real_unlinkat = dlsym(RTLD_NEXT, "unlinkat");
	sdn_real_mkdir = dlsym(RTLD_NEXT, "mkdir");
	sdn_real_mkdirat = dlsym(RTLD_NEXT, "mkdirat");
	sdn_real_rmdir = dlsym(RTLD_NEXT, "rmdir");
	sdn_real_link = dlsym(RTLD_NEXT, "link");
	sdn_real_symlink = dlsym(RTLD_NEXT, "symlink");
	sdn_real_open = dlsym(RTLD_NEXT, "open");
	sdn_real_openat = dlsym(RTLD_NEXT, "openat");
	int budget_s = sdn_meta_env_seconds("SDN_FS_METADATA_BUDGET", 30);
	int acquire_s = sdn_meta_env_seconds("SDN_FS_METADATA_ACQUIRE", 5);
	sdn_meta_configure(sdn_meta_env_disabled(), budget_s * 1000, acquire_s * 1000);
	sdn_meta_start_watchdog(NULL);
}

#endif
