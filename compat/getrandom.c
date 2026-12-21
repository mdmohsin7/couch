/* couch compat shim for old TV kernels (< 3.17) that lack the getrandom syscall.
 * Preloaded into sandboxes only when the kernel returns ENOSYS for getrandom.
 * Tries the real syscall first, then falls back to /dev/urandom. */
#define _GNU_SOURCE
#include <errno.h>
#include <fcntl.h>
#include <unistd.h>
#include <sys/syscall.h>
#include <sys/types.h>

static ssize_t from_urandom(void *buf, size_t len) {
	int fd = open("/dev/urandom", O_RDONLY | O_CLOEXEC);
	if (fd < 0) return -1;
	size_t got = 0;
	while (got < len) {
		ssize_t n = read(fd, (char *)buf + got, len - got);
		if (n < 0) {
			if (errno == EINTR) continue;
			close(fd);
			return -1;
		}
		if (n == 0) break;
		got += (size_t)n;
	}
	close(fd);
	return (ssize_t)got;
}

ssize_t getrandom(void *buf, size_t len, unsigned flags) {
	long r = syscall(SYS_getrandom, buf, len, flags);
	if (r >= 0 || errno != ENOSYS) return r;
	return from_urandom(buf, len);
}

int getentropy(void *buf, size_t len) {
	if (len > 256) { errno = EIO; return -1; }
	ssize_t r = getrandom(buf, len, 0);
	if (r != (ssize_t)len) { if (r >= 0) errno = EIO; return -1; }
	return 0;
}
