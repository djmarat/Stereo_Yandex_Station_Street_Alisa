#define _POSIX_C_SOURCE 200809L
#ifdef __APPLE__
#define _DARWIN_C_SOURCE
#endif

#include <arpa/inet.h>
#include <errno.h>
#include <fcntl.h>
#include <netinet/tcp.h>
#include <poll.h>
#include <signal.h>
#include <stddef.h>
#include <stdint.h>
#include <stdlib.h>
#include <string.h>
#include <sys/mman.h>
#include <sys/resource.h>
#include <sys/socket.h>
#include <sys/stat.h>
#include <sys/uio.h>
#include <sys/un.h>
#include <time.h>
#include <unistd.h>
#include "../pcm-tee/pcm_stats.h"
#ifdef __linux__
#include <sys/prctl.h>
#endif

/* Test namespace is compile-time only; the shipped executables use /run. */
#ifdef BRIDGE_SYNTHETIC_TEST
#define PARENT "."
#define LEAF "runtime"
#define PARENT_OWNER geteuid()
#else
#define PARENT "/run"
#define LEAF "street-bt-pcm-tee"
#define PARENT_OWNER ((uid_t)0)
#endif
#define NAME "pcm.sock"
enum { HEADER = 52, FRAME = 4, MAX_FRAMES = 1024 };
static unsigned char input[HEADER + FRAME * MAX_FRAMES];
static volatile sig_atomic_t stopping;
static pcm_stats *diag;
enum {
    B_RATE = 3, B_GEN, B_RECEIVED, B_TRUNC, B_HEADER, B_SESSION, B_GENERATION, B_GEOMETRY,
    B_ORDER, B_CUTOFF, B_RATE_REJECT, B_AGE_REJECT, B_ACCEPTED,
    B_TCP_TRIED, B_TCP_CONNECTED, B_TCP_CONNECT_FAIL, B_TCP_WRITE_FAIL,
    B_TCP_WRITES, B_TCP_BYTES, B_TCP_RESETS, B_RECV_ERR,
    B_GAP_REJECT, B_TCP_TOO_LATE, B_STOP_DROP,
    /* v1 reserved words; indices 0–26 are unchanged. */
    B_SEND_AGAIN, B_SEND_PARTIAL, B_SEND_ZERO, B_SEND_ERROR, B_LAST_SEND_ERRNO,
    B_GAP_POLL_TIMEOUT, B_GAP_POLL_FLAGS, B_GAP_POLL_ERROR,
    B_PEER_POLL_RESET, B_LAST_PEER_FLAGS, B_IDLE_RESET, B_LAST_CONNECT_ERRNO,
    B_LAST_GAP_FLAGS, B_LAST_GAP_ERRNO, B_LAST_PEER_ERRNO,
    B_PENDING_COMPLETED, B_PENDING_DEADLINE, B_PENDING_POLL_ERROR,
    B_PENDING_POLL_FLAGS, B_LAST_PENDING_ERRNO, B_LAST_PENDING_FLAGS, B_SEND_INTERRUPTED,
    B_GENERATION_TRANSITIONS, B_GENERATIONS_READY,
};
_Static_assert(B_TCP_WRITE_FAIL == 19 && B_STOP_DROP == 26, "v1 word positions");
_Static_assert(B_PENDING_POLL_ERROR == 44 && B_PENDING_POLL_FLAGS == 45 &&
               B_GENERATION_TRANSITIONS == 49 && B_GENERATIONS_READY == 50,
               "v1 reserved-word extensions");
enum { B_ARGS = 1, B_UNSAFE, B_BAD_CLOCK, B_BIND_FAIL, B_READY };

static void stop(int signo) { (void)signo; stopping = 1; }

static void wipe(void)
{
    volatile unsigned char *p = input;
    for (size_t i = 0; i < sizeof input; ++i) p[i] = 0;
}

static int safe_process(void)
{
    const struct rlimit limit = {0, 0};
    struct sigaction sa = {0};
    if (setrlimit(RLIMIT_CORE, &limit) || mlock(input, sizeof input)) return -1;
#ifdef __linux__
    if (prctl(PR_SET_DUMPABLE, 0L, 0L, 0L, 0L)) return -1;
#endif
    sigemptyset(&sa.sa_mask);
    sa.sa_handler = stop;
    if (sigaction(SIGINT, &sa, NULL) || sigaction(SIGTERM, &sa, NULL)) return -1;
    sa.sa_handler = SIG_IGN;
    return sigaction(SIGPIPE, &sa, NULL);
}

static int new_socket(int domain, int type)
{
    int fd = socket(domain, type, 0);
    if (fd < 0) return -1;
    if (fcntl(fd, F_SETFL, O_NONBLOCK) == 0 && fcntl(fd, F_SETFD, FD_CLOEXEC) == 0)
        return fd;
    int error = errno;
    close(fd);
    errno = error;
    return -1;
}

struct receiver { int parent, dir, fd, made, bound; };

static int bind_receiver(struct receiver *r)
{
    struct stat st;
    struct sockaddr_un addr = {0};
    r->parent = open(PARENT, O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC);
    if (r->parent < 0 || fstat(r->parent, &st) || st.st_uid != PARENT_OWNER ||
        (st.st_mode & 0022)) return -1;
    if (!mkdirat(r->parent, LEAF, 0700)) r->made = 1;
    else if (errno != EEXIST && errno != EACCES && errno != EPERM && errno != EROFS) return -1;
    /* An unprivileged process can use a pre-provisioned private leaf under /run. */
    r->dir = openat(r->parent, LEAF, O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC);
    if (r->dir < 0 || fstat(r->dir, &st) || st.st_uid != geteuid() ||
        (st.st_mode & 07777) != 0700 || fchdir(r->dir)) return -1;
    r->fd = new_socket(AF_UNIX, SOCK_DGRAM);
    int bytes = 16384;
    if (r->fd < 0 || setsockopt(r->fd, SOL_SOCKET, SO_RCVBUF, &bytes, sizeof bytes)) return -1;
    addr.sun_family = AF_UNIX;
    memcpy(addr.sun_path, NAME, sizeof NAME);
    umask(0177);
    if (bind(r->fd, (struct sockaddr *)&addr, sizeof addr)) return -1;
    r->bound = 1;
    if (fstatat(r->dir, NAME, &st, AT_SYMLINK_NOFOLLOW) || !S_ISSOCK(st.st_mode) ||
        st.st_uid != geteuid() || (st.st_mode & 07777) != 0600) return -1;
    return 0;
}

static void cleanup_receiver(struct receiver *r)
{
    if (r->fd >= 0) close(r->fd);
    if (r->bound) (void)unlinkat(r->dir, NAME, 0);
    if (r->dir >= 0) close(r->dir);
    if (r->made) (void)unlinkat(r->parent, LEAF, AT_REMOVEDIR);
    if (r->parent >= 0) close(r->parent);
}

static int number(const char *p, uint64_t max, uint64_t *out)
{
    uint64_t n = 0;
    for (; *p; ++p) {
        if (*p < '0' || *p > '9') return -1;
        unsigned dig = (unsigned)(*p - '0');
        if (n > (max - dig) / 10) return -1;
        n = n * 10 + dig;
    }
    if (!n) return -1;
    *out = n;
    return 0;
}

static uint64_t le(size_t off, unsigned bytes)
{
    uint64_t n = 0;
    for (unsigned i = 0; i < bytes; ++i) n |= (uint64_t)input[off+i] << (8*i);
    return n;
}

#define MAX_POSITION UINT64_C(0xffffffffff)
#define MAX_GENERATION UINT64_C(0xffffff)

static int shape(ssize_t bytes, int flags, uint64_t session, uint64_t generation,
                 int generations)
{
    unsigned reason;
    if (flags & (MSG_TRUNC | MSG_CTRUNC)) reason = B_TRUNC;
    else if (bytes < HEADER || memcmp(input, "BTPC", 4) || le(4, 2) != 1 ||
             le(6, 2) != HEADER || le(12, 2) != 2 || le(14, 2) != 2) reason = B_HEADER;
    else if (le(28, 8) != session) reason = B_SESSION;
    else {
        uint64_t candidate = le(36, 8);
        if (candidate < generation || candidate > MAX_GENERATION ||
            (!generations && candidate != generation)) {
            stat_inc(diag, B_GENERATION);
            return 0;
        }
        uint64_t frames = le(16, 4), rate = le(8, 4);
        if (frames && frames <= MAX_FRAMES && bytes == (ssize_t)(HEADER + FRAME * frames) &&
            (rate == 44100 || rate == 48000) && le(44, 8) <= MAX_POSITION - frames) return 1;
        reason = B_GEOMETRY;
    }
    stat_inc(diag, reason);
    return 0;
}

static int connect_local(uint16_t port)
{
    struct sockaddr_in addr = {0};
    int fd = new_socket(AF_INET, SOCK_STREAM);
    if (fd < 0) {
        stat_put(diag, B_LAST_CONNECT_ERRNO, (uint32_t)errno);
        return -1;
    }
    int one = 1, send_bytes = 8192;
    const struct linger abortive = {1, 0};
    if (setsockopt(fd, IPPROTO_TCP, TCP_NODELAY, &one, sizeof one) ||
        setsockopt(fd, SOL_SOCKET, SO_LINGER, &abortive, sizeof abortive)) goto fail;
    addr.sin_family = AF_INET;
    addr.sin_port = htons(port);
    addr.sin_addr.s_addr = htonl(INADDR_LOOPBACK);
    if (connect(fd, (struct sockaddr *)&addr, sizeof addr)) {
        if (errno != EINPROGRESS) goto fail;
        struct pollfd p = {fd, POLLOUT, 0};
        int err = -1;
        socklen_t len = sizeof err;
        int n = poll(&p, 1, 5);
        if (n < 0) goto fail;
        if (!n) { errno = ETIMEDOUT; goto fail; }
        if (getsockopt(fd, SOL_SOCKET, SO_ERROR, &err, &len)) goto fail;
        if (err || !(p.revents & POLLOUT)) { errno = err ? err : EIO; goto fail; }
    }
    /* Darwin may replace a pre-connect SO_SNDBUF during TCP setup. */
    if (!setsockopt(fd, SOL_SOCKET, SO_SNDBUF, &send_bytes, sizeof send_bytes)) return fd;
fail:
    stat_put(diag, B_LAST_CONNECT_ERRNO, (uint32_t)errno);
    close(fd);
    return -1;
}

static uint64_t monotonic_ns(void)
{
    struct timespec ts;
    if (clock_gettime(CLOCK_MONOTONIC, &ts)) return 0;
    return (uint64_t)ts.tv_sec * UINT64_C(1000000000) + (uint64_t)ts.tv_nsec;
}

/* Used only immediately before aborting a downstream socket. SO_ERROR clears. */
static void peer_error(int fd, unsigned word)
{
    if (!diag) return;
    int error = 0;
    socklen_t size = sizeof error;
    if (getsockopt(fd, SOL_SOCKET, SO_ERROR, &error, &size)) error = errno;
    stat_put(diag, word, (uint32_t)error);
}

#define AGE_NS UINT64_C(60000000)
#define IDLE_NS UINT64_C(120000000)
#define PENDING_NS UINT64_C(50000000)
#define NS_PER_MS UINT64_C(1000000)

static unsigned forward_pcm(int tcp, size_t bytes, size_t gap, uint64_t deadline)
{
    /* Keep only the existing locked input and the static silence. While this
       frame is pending the receiver never consumes another Unix datagram. */
    static unsigned char silence[FRAME * (48000 / 50)];
    struct iovec v[] = {{silence, gap * FRAME}, {input + HEADER, bytes}};
    struct msghdr msg = {0};
    msg.msg_iov = v + !gap;
    msg.msg_iovlen = gap ? 2 : 1;
    size_t remaining = bytes + gap * FRAME;
    int pending = 0, wait_writable = 0;
    for (;;) {
        if (stopping) return B_STOP_DROP;
        uint64_t now = monotonic_ns();
        if (!now || now >= deadline) {
            if (!pending) return B_TCP_TOO_LATE;
            stat_inc(diag, B_PENDING_DEADLINE);
            return B_TCP_WRITE_FAIL;
        }
        if (wait_writable) {
            struct pollfd p = {tcp, POLLIN | POLLOUT, 0};
            int n = poll(&p, 1, (int)((deadline - now + NS_PER_MS - 1) / NS_PER_MS));
            if (n < 0) {
                int error = errno;
                if (error == EINTR) continue;
                stat_inc(diag, B_PENDING_POLL_ERROR);
                stat_put(diag, B_LAST_PENDING_ERRNO, (uint32_t)error);
                return B_TCP_WRITE_FAIL;
            }
            if (!n) continue;  /* Recheck absolute deadline, not relative time spent. */
            if (p.revents != POLLOUT) {
                stat_inc(diag, B_PENDING_POLL_FLAGS);
                stat_put(diag, B_LAST_PENDING_FLAGS, (uint32_t)p.revents);
                peer_error(tcp, B_LAST_PENDING_ERRNO);
                return B_TCP_WRITE_FAIL;
            }
            wait_writable = 0;
            continue;  /* Check stop and age again before sending the suffix. */
        }
        ssize_t n = sendmsg(tcp, &msg, 0);
        if (n == (ssize_t)remaining) {
            if (pending) stat_inc(diag, B_PENDING_COMPLETED);
            return 0;
        }
        pending = 1;
        if (n > 0) {
            stat_inc(diag, B_SEND_PARTIAL);
            size_t used = (size_t)n;
            remaining -= used;
            while (used >= msg.msg_iov->iov_len) {
                used -= msg.msg_iov->iov_len;
                ++msg.msg_iov;
                --msg.msg_iovlen;
            }
            msg.msg_iov->iov_base = (unsigned char *)msg.msg_iov->iov_base + used;
            msg.msg_iov->iov_len -= used;
            continue;
        }
        if (!n) {
            stat_inc(diag, B_SEND_ZERO);
            return B_TCP_WRITE_FAIL;
        }
        int error = errno;
        stat_put(diag, B_LAST_SEND_ERRNO, (uint32_t)error);
        if (error == EAGAIN || error == EWOULDBLOCK) {
            stat_inc(diag, B_SEND_AGAIN);
            wait_writable = 1;
        } else if (error == EINTR) {
            stat_inc(diag, B_SEND_INTERRUPTED);
        } else {
            stat_inc(diag, B_SEND_ERROR);
            return B_TCP_WRITE_FAIL;
        }
    }
}

struct stream {
    int fd;
    uint64_t generation, expected, last_stamp, started, cutoff, sent_at;
};

static void reset(struct stream *s)
{
    int had_fd = s->fd >= 0;
    if (had_fd) close(s->fd);  /* Enabled SO_LINGER with zero timeout. */
    s->fd = -1;
    s->sent_at = 0;
    uint64_t now = monotonic_ns();
    s->cutoff = now ? now : UINT64_MAX;
    if (had_fd) stat_inc(diag, B_TCP_RESETS);
}

static void handle_pcm(struct stream *s, size_t bytes, uint64_t rate, uint16_t port)
{
    uint64_t now = monotonic_ns(), stamp = le(20, 8), first = le(44, 8);
    uint64_t candidate = le(36, 8);
    int advance = candidate > s->generation;
    if ((!advance && first < s->expected) || stamp < s->started ||
        stamp < s->last_stamp || stamp > now) {
        stat_inc(diag, B_ORDER);
        return;
    }
    if (advance) {
        unsigned reason = now - stamp > AGE_NS ? B_AGE_REJECT :
                          le(8, 4) != rate ? B_RATE_REJECT : 0;
        if (reason || stopping) {
            stat_inc(diag, stopping ? B_STOP_DROP : reason);
            return;
        }
        reset(s);
        /* TCP cutoffs and frame positions belong to the old generation.
           Keep the timestamp guard, but allow this packet and queued newer
           packets to start the new stream without replaying the old one. */
        s->cutoff = 0;
        s->generation = candidate;
        stat_put(diag, B_GEN, (uint32_t)candidate);
        stat_inc(diag, B_GENERATION_TRANSITIONS);
    }
    uint64_t gap = s->fd >= 0 ? first - s->expected : 0;
    /* Preserve the high-water marks on failure; resetting TCP cannot rewind BTPC. */
    s->expected = first + le(16, 4);
    s->last_stamp = stamp;
    if (stamp <= s->cutoff) {
        stat_inc(diag, B_CUTOFF);
        return;
    }
    unsigned reason = now - stamp > AGE_NS ? B_AGE_REJECT : le(8, 4) != rate ? B_RATE_REJECT :
                      gap > rate / 50 ? B_GAP_REJECT : 0;
    if (reason) {
        stat_inc(diag, reason);
        if (s->fd >= 0) reset(s);
        return;
    }
    stat_inc(diag, B_ACCEPTED);
    /* Gap <= 20 ms here. Count that additional silence against the age budget. */
    uint64_t padding_ns = (gap * UINT64_C(1000000000) + rate - 1) / rate;
    if (s->fd < 0) {
        stat_inc(diag, B_TCP_TRIED);
        s->fd = connect_local(port);
        stat_inc(diag, s->fd < 0 ? B_TCP_CONNECT_FAIL : B_TCP_CONNECTED);
    }
    now = monotonic_ns();
    unsigned no_write = s->fd < 0 ? B_TCP_CONNECT_FAIL : stopping ? B_STOP_DROP :
                        now < stamp || now - stamp > AGE_NS - padding_ns ? B_TCP_TOO_LATE : 0;
    if (!no_write) {
        uint64_t deadline = stamp + AGE_NS - padding_ns;
        if (deadline > now + PENDING_NS) deadline = now + PENDING_NS;
        if (s->sent_at && deadline > s->sent_at + IDLE_NS) deadline = s->sent_at + IDLE_NS;
        no_write = forward_pcm(s->fd, bytes, (size_t)gap, deadline);
    }
    if (no_write) {
        if (no_write != B_TCP_CONNECT_FAIL) stat_inc(diag, no_write);
        reset(s);
        return;
    }
    s->sent_at = monotonic_ns();
    stat_inc(diag, B_TCP_WRITES);
    stat_add(diag, B_TCP_BYTES, (uint32_t)(bytes + gap * FRAME));
}

static int wait_ms(const struct stream *s)
{
    if (s->fd < 0) return 120;
    uint64_t now = monotonic_ns();
    if (now < s->sent_at || now - s->sent_at >= IDLE_NS) return 0;
    return (int)((IDLE_NS - (now - s->sent_at) + NS_PER_MS - 1) / NS_PER_MS);
}

int main(int argc, char **argv)
{
    diag = stat_map("BT_PCM_BRIDGE_STATS", PARENT, PARENT_OWNER, LEAF, "bridge.stats", BRIDGE_MAGIC);
    uint64_t rate, port, session, generation;
    if (argc != 5 || number(argv[1], 48000, &rate) || (rate != 44100 && rate != 48000) ||
        number(argv[2], 65535, &port) || number(argv[3], UINT64_MAX, &session) ||
        number(argv[4], MAX_GENERATION, &generation)) {
        stat_put(diag, ST_INIT, B_ARGS);
        return 2;
    }
    stat_put(diag, B_RATE, (uint32_t)rate);
    stat_put(diag, B_GEN, (uint32_t)generation);
    if (safe_process()) {
        stat_put(diag, ST_INIT, B_UNSAFE);
        return 1;
    }
    const char *enable_generations = getenv("BT_PCM_BRIDGE_GENERATIONS");
    int generations = enable_generations && !strcmp(enable_generations, "1");
    umask(0077);
    struct receiver r = {-1, -1, -1, 0, 0};
    struct stream s = {.fd = -1, .generation = generation, .started = monotonic_ns()};
    int result = 1;
    if (!s.started || bind_receiver(&r)) {
        stat_put(diag, ST_INIT, s.started ? B_BIND_FAIL : B_BAD_CLOCK);
        goto done;
    }
    if (generations) stat_put(diag, B_GENERATIONS_READY, 1);
    stat_put(diag, ST_INIT, B_READY);
    result = 0;
    while (!stopping) {
        struct pollfd p[] = {{r.fd, POLLIN, 0}, {s.fd, POLLIN, 0}};
        if (poll(p, 2, wait_ms(&s)) < 0) {
            if (errno == EINTR) continue;
            result = 1;
            break;
        }
        if (s.fd >= 0 && p[1].revents) {
            stat_inc(diag, B_PEER_POLL_RESET);
            stat_put(diag, B_LAST_PEER_FLAGS, (uint32_t)p[1].revents);
            peer_error(s.fd, B_LAST_PEER_ERRNO);
            reset(&s);
        } else if (s.fd >= 0 && !wait_ms(&s)) {
            stat_inc(diag, B_IDLE_RESET);
            reset(&s);
        }
        if (p[0].revents & (POLLERR | POLLHUP | POLLNVAL)) {
            result = 1;
            break;
        }
        if (!(p[0].revents & POLLIN) || stopping) continue;
        struct iovec v = {input, sizeof input};
        struct msghdr msg = {0};
        msg.msg_iov = &v;
        msg.msg_iovlen = 1;
        ssize_t n = recvmsg(r.fd, &msg, 0);
        if (n < 0) stat_inc(diag, B_RECV_ERR);
        else {
            stat_inc(diag, B_RECEIVED);
            if (stopping) stat_inc(diag, B_STOP_DROP);
            else if (shape(n, msg.msg_flags, session, s.generation, generations))
                handle_pcm(&s, (size_t)n - HEADER, rate, (uint16_t)port);
        }
        wipe();
    }
done:
    reset(&s);
    cleanup_receiver(&r);
    wipe();
    return result;
}
