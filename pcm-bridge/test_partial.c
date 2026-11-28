/* Test-only fault injection; all successful sends use the real TCP FD. */
#include <errno.h>
#include <poll.h>
#include <stddef.h>
#include <sys/socket.h>
#include <sys/uio.h>

static int stalled_fd = -1;
static int gap_stall_fd = -1;
static int once;

int synthetic_poll(struct pollfd *p, nfds_t count, int timeout)
{
    if (count == 1 && p->fd == stalled_fd && p->events == (POLLIN | POLLOUT))
        return poll(NULL, 0, timeout);
    if (count == 1 && p->fd == gap_stall_fd && p->events == POLLOUT && !timeout) {
        p->revents = 0;
        return 0;
    }
    if (count == 1 && p->fd == gap_stall_fd && p->events == (POLLIN | POLLOUT)) {
        int n = poll(p, count, timeout);
        if (n > 0 && p->revents == POLLOUT) gap_stall_fd = -1;
        return n;
    }
    return poll(p, count, timeout);
}

ssize_t synthetic_sendmsg(int fd, const struct msghdr *msg, int flags)
{
    size_t len = msg->msg_iov[0].iov_len;
    if (fd == gap_stall_fd && msg->msg_iovlen == 2) {
        errno = EAGAIN;
        return -1;
    }
    if (msg->msg_iovlen == 2 && len == 8 && msg->msg_iov[1].iov_len == 8) {
        struct msghdr clipped = *msg;
        struct iovec v[] = {msg->msg_iov[0], {msg->msg_iov[1].iov_base, 2}};
        clipped.msg_iov = v;
        return sendmsg(fd, &clipped, flags);
    }
    if (msg->msg_iovlen == 1 && (len == 8 || len == 12)) {
        struct msghdr clipped = *msg;
        struct iovec v = {msg->msg_iov[0].iov_base, 3};
        clipped.msg_iov = &v;
        return sendmsg(fd, &clipped, flags);
    }
    if (msg->msg_iovlen == 1 && len == 5) {
        stalled_fd = fd;
        errno = EAGAIN;
        return -1;
    }
    if (msg->msg_iovlen == 1 && len == 16 && !once) {
        once = 1;
        errno = EAGAIN;
        return -1;
    }
    ssize_t n = sendmsg(fd, msg, flags);
    /* The 20-byte fixture opener arms pressure on the next gapped send.
       Only a real pending POLLOUT clears it; no sleep or reader race. */
    if (msg->msg_iovlen == 1 && len == 20 && n == 20) gap_stall_fd = fd;
    return n;
}
