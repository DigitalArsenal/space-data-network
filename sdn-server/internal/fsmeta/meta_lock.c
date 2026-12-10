#include "meta_lock.h"

#include <errno.h>
#include <pthread.h>
#include <signal.h>
#include <stdint.h>
#include <stdio.h>
#include <string.h>
#include <time.h>
#include <unistd.h>

static pthread_mutex_t sdn_meta_mu = PTHREAD_MUTEX_INITIALIZER;
static pthread_cond_t sdn_meta_cv = PTHREAD_COND_INITIALIZER;
static int sdn_meta_is_held;
static int sdn_meta_disabled;
static int sdn_meta_budget_ms = 30000;
static int sdn_meta_acquire_ms = 5000;
static int64_t sdn_meta_held_since_ms;
static int (*sdn_meta_overdue)(void);
static int sdn_meta_watchdog_started;
static int sdn_meta_saw_overdue;

static int64_t sdn_meta_now_ms(void) {
	struct timespec ts;
	clock_gettime(CLOCK_MONOTONIC, &ts);
	return (int64_t)ts.tv_sec * 1000 + ts.tv_nsec / 1000000L;
}

static void sdn_meta_add_ms(struct timespec *ts, int ms) {
	ts->tv_sec += ms / 1000;
	ts->tv_nsec += (long)(ms % 1000) * 1000000L;
	if (ts->tv_nsec >= 1000000000L) {
		ts->tv_sec += 1;
		ts->tv_nsec -= 1000000000L;
	}
}

void sdn_meta_configure(int disabled, int budget_ms, int acquire_ms) {
	if (budget_ms < 200) {
		budget_ms = 200;
	}
	if (acquire_ms < 50) {
		acquire_ms = 50;
	}
	pthread_mutex_lock(&sdn_meta_mu);
	sdn_meta_disabled = disabled ? 1 : 0;
	sdn_meta_budget_ms = budget_ms;
	sdn_meta_acquire_ms = acquire_ms;
	if (disabled) {
		sdn_meta_is_held = 0;
		pthread_cond_broadcast(&sdn_meta_cv);
	}
	pthread_mutex_unlock(&sdn_meta_mu);
}

int sdn_meta_enter(void) {
	pthread_mutex_lock(&sdn_meta_mu);
	if (sdn_meta_disabled) {
		pthread_mutex_unlock(&sdn_meta_mu);
		return 0;
	}
	struct timespec deadline;
	clock_gettime(CLOCK_REALTIME, &deadline);
	sdn_meta_add_ms(&deadline, sdn_meta_acquire_ms);
	while (sdn_meta_is_held) {
		int rc = pthread_cond_timedwait(&sdn_meta_cv, &sdn_meta_mu, &deadline);
		if (rc == ETIMEDOUT) {
			pthread_mutex_unlock(&sdn_meta_mu);
			errno = EAGAIN;
			return -1;
		}
	}
	sdn_meta_is_held = 1;
	sdn_meta_held_since_ms = sdn_meta_now_ms();
	pthread_mutex_unlock(&sdn_meta_mu);
	return 0;
}

void sdn_meta_leave(void) {
	pthread_mutex_lock(&sdn_meta_mu);
	if (!sdn_meta_disabled) {
		sdn_meta_is_held = 0;
		pthread_cond_signal(&sdn_meta_cv);
	}
	pthread_mutex_unlock(&sdn_meta_mu);
}

int sdn_meta_held(void) {
	pthread_mutex_lock(&sdn_meta_mu);
	int held = sdn_meta_is_held;
	pthread_mutex_unlock(&sdn_meta_mu);
	return held;
}

int sdn_meta_overdue_flag(void) {
	pthread_mutex_lock(&sdn_meta_mu);
	int saw = sdn_meta_saw_overdue;
	pthread_mutex_unlock(&sdn_meta_mu);
	return saw;
}

static void *sdn_meta_watch(void *unused) {
	(void)unused;
	for (;;) {
		usleep(50 * 1000);
		pthread_mutex_lock(&sdn_meta_mu);
		int budget = sdn_meta_budget_ms;
		int overdue = !sdn_meta_disabled && sdn_meta_is_held &&
			(sdn_meta_now_ms() - sdn_meta_held_since_ms) >= budget;
		int (*hook)(void) = sdn_meta_overdue;
		if (overdue) {
			sdn_meta_saw_overdue = 1;
			/* Drop the userspace gate so waiters are not stranded if the
			 * process survives. The kernel lock, if still held, is released
			 * only when this process dies. */
			sdn_meta_is_held = 0;
			pthread_cond_broadcast(&sdn_meta_cv);
		}
		pthread_mutex_unlock(&sdn_meta_mu);
		if (!overdue) {
			continue;
		}
		static const char msg[] =
			"[fsmeta] a directory-mutating syscall stayed in the kernel past its budget; "
			"stopping this process so it cannot keep fseventsd blocked on an OpenZFS krwlock\n";
		ssize_t wrote = write(2, msg, sizeof msg - 1);
		if (wrote < 0) {
			/* stderr is best-effort; the signal below is the point. */
		}
		if (hook != NULL && hook() != 0) {
			continue;
		}
		kill(getpid(), SIGKILL);
		return NULL;
	}
}

static int sdn_meta_test_overdue(void) {
	return 1;
}

void sdn_meta_start_test_watchdog(void) {
	sdn_meta_start_watchdog(sdn_meta_test_overdue);
}

void sdn_meta_start_watchdog(int (*overdue)(void)) {
	pthread_mutex_lock(&sdn_meta_mu);
	sdn_meta_overdue = overdue;
	if (sdn_meta_watchdog_started) {
		pthread_mutex_unlock(&sdn_meta_mu);
		return;
	}
	sdn_meta_watchdog_started = 1;
	pthread_mutex_unlock(&sdn_meta_mu);
	pthread_t thread;
	if (pthread_create(&thread, NULL, sdn_meta_watch, NULL) == 0) {
		pthread_detach(thread);
	}
}
