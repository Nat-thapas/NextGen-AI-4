/*
 * Anchor for running programs with a fork server (see docs/FORK_SERVER.md).
 *
 * isolate runs this in a box in place of the program. Its stdin must be a
 * Unix socket. It sends its user and group IDs ("<uid> <gid>") with these
 * file descriptors, in this order (src/sandbox/inject.go, InjectFDNames):
 * its ipc, uts, net, pid and mount namespaces, the box's root directory,
 * and its own stdout and stderr. Then it waits until the other end of the
 * socket is closed, and exits; isolate then ends the run.
 *
 * It first makes itself non-dumpable, so that the program (which runs as the
 * same user) can't ptrace it or open its file descriptors through /proc.
 *
 * It must be single-threaded and must not fork: RLIMIT_NPROC counts it among
 * the box user's processes.
 *
 * Build it statically, so that it doesn't depend on the libraries visible in
 * the box: gcc -static -O2 -o anchor anchor.c
 */
#include <errno.h>
#include <fcntl.h>
#include <stdio.h>
#include <string.h>
#include <sys/prctl.h>
#include <sys/socket.h>
#include <sys/uio.h>
#include <unistd.h>

#define NFDS 8

static int fail(const char *what)
{
	fprintf(stderr, "anchor: %s: %s\n", what, strerror(errno));
	return 1;
}

int main(void)
{
	static const char *const namespaces[] = { "ipc", "uts", "net", "pid", "mnt" };
	int fds[NFDS];
	char path[64], message[64], buf[1];

	if (prctl(PR_SET_DUMPABLE, 0, 0, 0, 0) != 0)
		return fail("prctl(PR_SET_DUMPABLE)");

	for (int i = 0; i < 5; i++) {
		snprintf(path, sizeof(path), "/proc/self/ns/%s", namespaces[i]);
		fds[i] = open(path, O_RDONLY | O_CLOEXEC);
		if (fds[i] < 0)
			return fail(path);
	}
	fds[5] = open("/", O_RDONLY | O_DIRECTORY | O_CLOEXEC);
	if (fds[5] < 0)
		return fail("/");
	fds[6] = STDOUT_FILENO;
	fds[7] = STDERR_FILENO;

	int length = snprintf(message, sizeof(message), "%d %d", (int)getuid(), (int)getgid());
	struct iovec iov = { .iov_base = message, .iov_len = (size_t)length };
	union {
		char buf[CMSG_SPACE(sizeof(fds))];
		struct cmsghdr align;
	} control;
	memset(&control, 0, sizeof(control));
	struct msghdr msg = {
		.msg_iov = &iov,
		.msg_iovlen = 1,
		.msg_control = control.buf,
		.msg_controllen = sizeof(control.buf),
	};
	struct cmsghdr *cmsg = CMSG_FIRSTHDR(&msg);
	cmsg->cmsg_level = SOL_SOCKET;
	cmsg->cmsg_type = SCM_RIGHTS;
	cmsg->cmsg_len = CMSG_LEN(sizeof(fds));
	memcpy(CMSG_DATA(cmsg), fds, sizeof(fds));

	ssize_t sent;
	do
		sent = sendmsg(STDIN_FILENO, &msg, MSG_NOSIGNAL);
	while (sent < 0 && errno == EINTR);
	if (sent != length)
		return fail("sendmsg");

	for (int i = 0; i < 6; i++)
		close(fds[i]);

	/* Wait for the executor to close the socket. */
	for (;;) {
		ssize_t n = read(STDIN_FILENO, buf, sizeof(buf));
		if (n == 0 || (n < 0 && errno != EINTR))
			return 0;
	}
}
