#define _GNU_SOURCE
#include <dlfcn.h>
#include <errno.h>
#include <fcntl.h>
#include <pthread.h>
#include <limits.h>
#include <stddef.h>
#include <stdint.h>
#include <stdlib.h>
#include <string.h>
#include <sys/socket.h>
#include <sys/stat.h>
#include <sys/types.h>
#include <sys/uio.h>
#include <sys/un.h>
#include <time.h>
#include <unistd.h>
#include <stdatomic.h>
#include "pcm_stats.h"
#ifndef __APPLE__
#include <sys/syscall.h>
#endif

typedef struct snd_pcm snd_pcm_t;
typedef struct snd_pcm_hw_params snd_pcm_hw_params_t;
#define EXPORT __attribute__((visibility("default")))
#define MAX_FRAMES 1024u
#define FRAME_BYTES 4u
_Static_assert(MAX_FRAMES <= SIZE_MAX / FRAME_BYTES, "bounded PCM byte count");
#define HEADER_BYTES 52u
#define POSITION_BITS 40u
#define POSITION_MASK ((UINT64_C(1) << POSITION_BITS) - 1)
#define MAX_TICKET (UINT64_MAX >> POSITION_BITS)
#define TRY_RESERVE 8u
#define HANDLES 16u
#define S16_LE 2
#if defined(PCM_TEE_TEST) && defined(PCM_TEE_TEST_RUNTIME)
#define TEE_LEAF "runtime" /* native bridge integration fixture only */
#elif defined(PCM_TEE_TEST)
#define TEE_LEAF "private"
#else
#define TEE_LEAF "street-bt-pcm-tee"
#endif
#ifdef PCM_TEE_TEST
#define SOCKET_DIR TEE_LEAF
#define TEE_PARENT "."
#define TEE_PARENT_UID geteuid()
#else
#define SOCKET_DIR "/run/" TEE_LEAF
#define TEE_PARENT "/run"
#define TEE_PARENT_UID ((uid_t)0)
#endif
#define SOCKET_PATH SOCKET_DIR "/pcm.sock"

#ifdef __APPLE__
#ifndef PCM_TEE_TEST
#error Darwin interposition is synthetic only
#endif
#define WRAP(name) tee_##name
#define LOOKUP(name) (&name)
#define GETTER(name) LOOKUP(name)
#define HOOK(name, ret, args) \
    extern ret name args; \
    static ret WRAP(name) args; \
    __attribute__((used, section("__DATA,__interpose"))) \
    static const void *const pair_##name[2] = { (const void *)&WRAP(name), (const void *)&name };
#else
#define WRAP(name) name
#define LOOKUP(name) dlsym(RTLD_NEXT, #name)
/* rc4 is the pointer-output ABI; ALSA_0.9 returns values. Never fall back. */
#define GETTER(name) dlvsym(RTLD_NEXT, #name, "ALSA_0.9.0rc4")
#define HOOK(name, ret, args) EXPORT ret name args;
#endif
#define RESOLVER(name, type) \
    static _Atomic(type) cached_##name; \
    static type resolve_##name(void) { \
        type fn = atomic_load_explicit(&cached_##name, memory_order_acquire); \
        if (!fn) { \
            fn = (type)LOOKUP(name); \
            if (fn) atomic_store_explicit(&cached_##name, fn, memory_order_release); \
        } \
        return fn; \
    }
_Static_assert(ATOMIC_POINTER_LOCK_FREE == 2, "lock-free original pointers required");

typedef long (*read_fn)(snd_pcm_t *, void *, unsigned long);
typedef int (*open_fn)(snd_pcm_t **, const char *, int, int);
typedef long (*write_fn)(snd_pcm_t *, const void *, unsigned long);
typedef long (*commit_fn)(snd_pcm_t *, unsigned long, unsigned long);
typedef int (*params_fn)(snd_pcm_t *, snd_pcm_hw_params_t *);
typedef int (*control_fn)(snd_pcm_t *);
typedef int (*set_fn)(snd_pcm_t *, int, int, unsigned, unsigned, int, unsigned);
typedef const char *(*name_fn)(snd_pcm_t *);
typedef size_t (*size_fn)(void);
typedef int (*rate_fn)(const snd_pcm_hw_params_t *, unsigned *, int *);
typedef int (*channels_fn)(const snd_pcm_hw_params_t *, unsigned *);
typedef int (*format_fn)(const snd_pcm_hw_params_t *, int *);
HOOK(snd_pcm_readi, long, (snd_pcm_t *, void *, unsigned long))
HOOK(snd_pcm_open, int, (snd_pcm_t **, const char *, int, int))
HOOK(snd_pcm_writei, long, (snd_pcm_t *, const void *, unsigned long))
HOOK(snd_pcm_mmap_commit, long, (snd_pcm_t *, unsigned long, unsigned long))
HOOK(snd_pcm_hw_params, int, (snd_pcm_t *, snd_pcm_hw_params_t *))
RESOLVER(snd_pcm_readi, read_fn)
RESOLVER(snd_pcm_open, open_fn)
RESOLVER(snd_pcm_writei, write_fn)
RESOLVER(snd_pcm_mmap_commit, commit_fn)
RESOLVER(snd_pcm_hw_params, params_fn)
HOOK(snd_pcm_close, int, (snd_pcm_t *))
HOOK(snd_pcm_hw_free, int, (snd_pcm_t *))
HOOK(snd_pcm_set_params, int, (snd_pcm_t *, int, int, unsigned, unsigned, int, unsigned))
RESOLVER(snd_pcm_close, control_fn)
RESOLVER(snd_pcm_hw_free, control_fn)
RESOLVER(snd_pcm_set_params, set_fn)
#ifdef __APPLE__
extern const char *snd_pcm_name(snd_pcm_t *);
extern size_t snd_pcm_hw_params_sizeof(void);
extern int snd_pcm_hw_params_current(snd_pcm_t *, snd_pcm_hw_params_t *);
extern int snd_pcm_hw_params_get_rate(const snd_pcm_hw_params_t *, unsigned *, int *);
extern int snd_pcm_hw_params_get_channels(const snd_pcm_hw_params_t *, unsigned *);
extern int snd_pcm_hw_params_get_format(const snd_pcm_hw_params_t *, int *);
#endif
static name_fn pcm_name;
static params_fn hw_current;
static rate_fn hw_rate;
static channels_fn hw_channels;
static format_fn hw_format;
static size_t hw_size;
static int tx = -1;
static int suppress_local; /* Constructor-only; acted on only for active capture. */
static pid_t owner_pid;
static uint64_t session_nonce;
static _Thread_local unsigned in_set_params;
static _Atomic unsigned continuity_lost;
static _Atomic uint32_t sent, transport_dropped;
enum {
    T_ORIGINALS = 3, T_LATE, T_SOCKET,
    T_PARAM_ATTEMPT, T_PARAM_OK, T_PARAM_ERR, T_PARAM_SUPERSEDED, T_SNAPSHOT_ERR, T_PUBLISHED,
    T_CONFIG_GEN, T_CONFIG_RATE, T_HW_FREE, T_CLOSE, T_SET_PARAMS,
    T_READ_POS, T_TRACKED_POS, T_TRACKED_FRAMES, T_TRACKED_NEG, T_SEND_ELIGIBLE,
    T_SEND_SKIPPED, T_SEND_ERRNO, T_SEND_TRIED, T_SENT, T_SEND_FAILED,
    T_READ_CALL, T_READ_MISSING, T_READ_INVALID, T_READ_FRAMES, T_PARAM_CALL, T_PARAM_MISSING,
    T_NO_TICKET, T_NESTED_SET, T_ATTEMPT_GEN, T_CONTINUITY_LOST, T_SNAPSHOT_REASON,
    T_CONFIG_REASON, T_SEND_GEN, T_READ_NEG, T_READ_ZERO,
    T_PLAY_OPEN = 42, T_PLAY_WRITEI = 46, T_PLAY_COMMIT = 50,
    T_PLAY_READY = 54, T_PLAY_UNTRACKED = 55, T_PLAY_LOSS = 56,
    T_SUPPRESSED_FRAMES = 57, T_SUPPRESS_READY = 58,
};
_Static_assert(T_READ_ZERO == 41 && T_SUPPRESS_READY < ST_WORDS, "tee stats layout");
enum { T_DISABLED = 1, T_BAD_SESSION, T_MISSING_ALSA, T_BAD_CONFIG, T_BAD_SOCKET, T_READY };
enum { O_READ = 1, O_PARAMS = 2, O_CLOSE = 4, O_HW_FREE = 8, O_SET = 16, O_ALL = 31 };
static _Atomic(pcm_stats *) diag;
static pid_t diag_pid;
static unsigned original_mask;
enum { R_BT, R_SPEAKERS, R_DEFAULT, R_OTHER, R_COUNT };
enum { P_OPEN = 1, P_WRITEI = 2, P_COMMIT = 4, PLAY_SLOTS = 8 };
static unsigned playback_ready; /* Published with diag. */
static _Atomic(snd_pcm_t *) playback[R_COUNT][PLAY_SLOTS];

static pcm_stats *tee_stats(void)
{
    pcm_stats *s = atomic_load_explicit(&diag, memory_order_acquire);
    return s && getpid() == diag_pid ? s : NULL;
}

static void late(pcm_stats *s, unsigned bit, int resolved)
{
    if (s && resolved && !(original_mask & bit)) stat_update(s, T_LATE, bit, 1);
}

static uint32_t bounded_frames(unsigned long n)
{
#if ULONG_MAX > UINT32_MAX
    if (n > UINT32_MAX) return UINT32_MAX;
#endif
    return (uint32_t)n;
}

static unsigned playback_route(const char *name)
{
    if (name && !strncmp(name, "bluetooth", sizeof "bluetooth")) return R_BT;
    if (name && !strncmp(name, "speakers", sizeof "speakers")) return R_SPEAKERS;
    if (name && !strncmp(name, "default", sizeof "default")) return R_DEFAULT;
    return R_OTHER;
}

static void playback_add(pcm_stats *s, unsigned word, uint32_t n)
{
    /* Keep playback contention out of the existing capture stats loss word. */
    _Atomic uint32_t *w = &s->w[word];
    uint32_t old = atomic_load_explicit(w, memory_order_relaxed);
    for (unsigned j = 0; j < 4; ++j) {
        uint32_t next = n > UINT32_MAX - old ? UINT32_MAX : old + n;
        if (next == old || atomic_compare_exchange_weak_explicit(w, &old, next,
                memory_order_relaxed, memory_order_relaxed)) return;
    }
    stat_put(s, T_PLAY_LOSS, 1);
}

/* Valid ALSA use: a successful open returns a fresh handle; callers finish
   using it before close. Remove before close can free/reuse it. No borrowed
   strings, ALSA getters, buffers, locks or allocations in the table. */
static void remember_playback(snd_pcm_t *pcm, unsigned route, pcm_stats *s)
{
    for (unsigned i = 0; i < PLAY_SLOTS; ++i) {
        snd_pcm_t *empty = NULL;
        if (atomic_compare_exchange_weak_explicit(&playback[route][i], &empty, pcm,
                memory_order_relaxed, memory_order_relaxed)) return;
    }
    playback_add(s, T_PLAY_UNTRACKED, 1);
}

static void account_playback(snd_pcm_t *pcm, unsigned word, uint32_t frames, pcm_stats *s)
{
    for (unsigned r = 0; r < R_COUNT; ++r)
        for (unsigned i = 0; i < PLAY_SLOTS; ++i)
            if (atomic_load_explicit(&playback[r][i], memory_order_relaxed) == pcm) {
                if (frames) playback_add(s, word + r, frames);
                else atomic_store_explicit(&playback[r][i], NULL, memory_order_relaxed);
                return;
            }
}

int WRAP(snd_pcm_open)(snd_pcm_t **out, const char *name, int stream, int mode)
{
    int before = errno;
    open_fn original = resolve_snd_pcm_open();
    errno = before;
    if (!original) return -ENOSYS;
    int rc = original(out, name, stream, mode);
    int after = errno;
    if (rc == 0 && stream == 0 && out && *out) { /* SND_PCM_STREAM_PLAYBACK */
        pcm_stats *s = tee_stats();
        if (s && (playback_ready & P_OPEN)) {
            unsigned r = playback_route(name);
            playback_add(s, T_PLAY_OPEN + r, 1);
            if (playback_ready & (P_WRITEI | P_COMMIT)) remember_playback(*out, r, s);
        }
    }
    errno = after;
    return rc;
}

/* Distinct API counters: a plugin can implement writei via mmap_commit.
   Never sum the two families or treat acceptance as audible output. */
#define PLAY_FRAMES_HOOK(name, type, argtype, bit, word) \
    long WRAP(name)(snd_pcm_t *pcm, argtype arg, unsigned long requested) { \
        int before = errno; \
        type original = resolve_##name(); \
        errno = before; \
        if (!original) return -ENOSYS; \
        long rc = original(pcm, arg, requested); \
        int after = errno; \
        if (pcm && rc > 0 && (unsigned long)rc <= requested) { \
            pcm_stats *s = tee_stats(); \
            if (s && (playback_ready & bit)) \
                account_playback(pcm, word, bounded_frames((unsigned long)rc), s); \
        } \
        errno = after; \
        return rc; \
    }
PLAY_FRAMES_HOOK(snd_pcm_writei, write_fn, const void *, P_WRITEI, T_PLAY_WRITEI)
PLAY_FRAMES_HOOK(snd_pcm_mmap_commit, commit_fn, unsigned long, P_COMMIT, T_PLAY_COMMIT)

EXPORT uint32_t bt_pcm_tee_counter_v1(unsigned id)
{
    switch (id) {
    case 0: return atomic_load_explicit(&sent, memory_order_relaxed);
    case 1: return atomic_load_explicit(&transport_dropped, memory_order_relaxed);
    case 2: return atomic_load_explicit(&continuity_lost, memory_order_relaxed);
    default: return 0;
    }
}

static void count(_Atomic uint32_t *counter)
{
    /* Only the thread holding guard writes these counters. */
    uint32_t n = atomic_load_explicit(counter, memory_order_relaxed);
    if (n != UINT32_MAX) atomic_store_explicit(counter, n + 1, memory_order_relaxed);
}
_Static_assert(__atomic_always_lock_free(8, 0), "lock-free cursor required");
_Static_assert(ATOMIC_INT_LOCK_FREE == 2, "lock-free loss flag required");

/* One bounded table. Cursor = generation:24 | next frame:40, or zero.
   Publish and retire cursor last/first, respectively. Read-side reservation
   does not wait for the guard; it counts a valid read even if sending drops. */
struct entry { _Atomic(snd_pcm_t *) pcm; _Atomic uint64_t cursor; uint64_t ticket; unsigned rate; };
static struct entry handles[HANDLES];
static uint64_t last_ticket;
static pthread_mutex_t guard = PTHREAD_MUTEX_INITIALIZER;

static int active(void) { return tx >= 0 && owner_pid == getpid(); }
static int selected(snd_pcm_t *pcm)
{
    const char *name = pcm ? pcm_name(pcm) : NULL;
    return name && strcmp(name, "bluetooth-capture") == 0;
}

static struct entry *find(snd_pcm_t *pcm)
{
    for (unsigned i = 0; i < HANDLES; ++i)
        if (atomic_load(&handles[i].pcm) == pcm) return &handles[i];
    return NULL;
}

static void clear(struct entry *e)
{
    atomic_store(&e->cursor, 0);
    atomic_store(&e->pcm, NULL);
    e->rate = 0;
    e->ticket = 0;
}

static struct entry *track(snd_pcm_t *pcm, uint64_t *tag)
{
    for (unsigned i = 0; i < HANDLES; ++i) {
        struct entry *e = &handles[i];
        if (atomic_load(&e->pcm) != pcm) continue;
        uint64_t gen = atomic_load(&e->cursor) >> POSITION_BITS;
        if (gen && atomic_load(&e->pcm) == pcm &&
            atomic_load(&e->cursor) >> POSITION_BITS == gen) {
            *tag = gen;
            return e;
        }
    }
    return NULL;
}

static int reserve_frames(struct entry *e, uint64_t tag, uint64_t n, uint64_t *first)
{
    uint64_t old = atomic_load(&e->cursor);
    for (unsigned i = 0; i < TRY_RESERVE; ++i) {
        if (old >> POSITION_BITS != tag) return 0;
        uint64_t offset = old & POSITION_MASK;
        /* Do not wrap into another generation. Seal until next hw_params. */
        uint64_t next = n <= POSITION_MASK - offset ? old + n : 0;
        if (atomic_compare_exchange_weak(&e->cursor, &old, next)) {
            *first = offset;
            return next != 0;
        }
    }
    /* Cannot publish an uncertain gap. Further capture fails closed. */
    atomic_store(&continuity_lost, 1);
    return 0;
}

static unsigned snapshot(snd_pcm_t *pcm, pcm_stats *s)
{
    /* Opaque ALSA struct, size checked against the pinned bounds in initialize. */
    _Alignas(max_align_t) unsigned char opaque[1024];
    snd_pcm_hw_params_t *current = (void *)opaque;
    unsigned rate = 0, channels = 0;
    int dir = 0, format = -1;
    unsigned reason;
    if (hw_current(pcm, current) != 0) reason = 1;
    else if (hw_rate(current, &rate, &dir) != 0 || dir != 0) reason = 2;
    else if (hw_channels(current, &channels) != 0) reason = 3;
    else if (hw_format(current, &format) != 0) reason = 4;
    else if (channels != 2 || format != S16_LE || (rate != 44100 && rate != 48000)) reason = 5;
    else return rate;
    stat_put(s, T_SNAPSHOT_REASON, reason);
    return 0;
}

static uint64_t begin_config(snd_pcm_t *pcm, pcm_stats *s)
{
    uint64_t ticket = 0;
    pthread_mutex_lock(&guard);
    struct entry *e = find(pcm);
    if (e) clear(e);
    if (selected(pcm)) {
        stat_inc(s, T_PARAM_ATTEMPT);
        if (last_ticket < MAX_TICKET && (e || (e = find(NULL)))) {
            e->ticket = ticket = ++last_ticket;
            atomic_store(&e->pcm, pcm);
            stat_put(s, T_ATTEMPT_GEN, (uint32_t)ticket);
        } else stat_inc(s, T_NO_TICKET);
    }
    pthread_mutex_unlock(&guard);
    return ticket;
}

static void finish_config(snd_pcm_t *pcm, uint64_t ticket, int rc, pcm_stats *s)
{
    stat_inc(s, rc == 0 ? T_PARAM_OK : T_PARAM_ERR);
    pthread_mutex_lock(&guard);
    struct entry *e = find(pcm);
    if (e && e->ticket == ticket) {
        if (rc == 0) {
            if (selected(pcm)) {
                e->rate = snapshot(pcm, s);
                if (!e->rate) stat_inc(s, T_SNAPSHOT_ERR);
            } else stat_inc(s, T_PARAM_SUPERSEDED);
        }
        if (e->rate) {
            atomic_store(&e->cursor, ticket << POSITION_BITS);
            stat_put(s, T_CONFIG_GEN, (uint32_t)ticket);
            stat_put(s, T_CONFIG_RATE, e->rate);
            stat_inc(s, T_PUBLISHED);
        } else clear(e);
    } else stat_inc(s, T_PARAM_SUPERSEDED);
    pthread_mutex_unlock(&guard);
}

int WRAP(snd_pcm_hw_params)(snd_pcm_t *pcm, snd_pcm_hw_params_t *request)
{
    int before = errno;
    params_fn original = resolve_snd_pcm_hw_params();
    pcm_stats *s = tee_stats();
    stat_inc(s, T_PARAM_CALL);
    if (!original) stat_inc(s, T_PARAM_MISSING);
    late(s, O_PARAMS, original != NULL);
    if (in_set_params) stat_inc(s, T_NESTED_SET);
    uint64_t ticket = original && pcm && !in_set_params && active() ? begin_config(pcm, s) : 0;
    errno = before;
    if (!original) return -ENOSYS;
    int rc = original(pcm, request);
    int after = errno;
    if (ticket) finish_config(pcm, ticket, rc, s);
    errno = after;
    return rc;
}

static void invalidate(snd_pcm_t *pcm, pcm_stats *s, unsigned counter)
{
    if (!pcm || !active()) return;
    pthread_mutex_lock(&guard);
    struct entry *e = find(pcm);
    if (e) {
        clear(e);
        if (counter) stat_inc(s, counter);
    }
    pthread_mutex_unlock(&guard);
}

#define INVALIDATING_HOOK(name, bit, counter) \
    int WRAP(name)(snd_pcm_t *pcm) { \
        int before = errno; \
        control_fn original = resolve_##name(); \
        pcm_stats *s = tee_stats(); \
        late(s, bit, original != NULL); \
        if (bit == O_CLOSE && s && pcm && (playback_ready & (P_WRITEI | P_COMMIT))) \
            account_playback(pcm, 0, 0, s); \
        invalidate(pcm, s, counter); \
        errno = before; \
        return original ? original(pcm) : -ENOSYS; \
    }
INVALIDATING_HOOK(snd_pcm_close, O_CLOSE, T_CLOSE)
INVALIDATING_HOOK(snd_pcm_hw_free, O_HW_FREE, T_HW_FREE)

int WRAP(snd_pcm_set_params)(snd_pcm_t *pcm, int format, int access, unsigned channels,
                            unsigned rate, int resample, unsigned latency)
{
    int before = errno;
    set_fn original = resolve_snd_pcm_set_params();
    pcm_stats *s = tee_stats();
    stat_inc(s, T_SET_PARAMS);
    late(s, O_SET, original != NULL);
    invalidate(pcm, NULL, 0);
    errno = before;
    if (!original) return -ENOSYS;
    ++in_set_params; /* A nested apply cannot publish before set_params returns. */
    int rc = original(pcm, format, access, channels, rate, resample, latency);
    int after = errno;
    --in_set_params;
    invalidate(pcm, NULL, 0);
    errno = after;
    return rc;
}

static void le(unsigned char *p, uint64_t x, unsigned n)
{
    for (unsigned i = 0; i < n; ++i) { p[i] = (unsigned char)x; x >>= 8; }
}

static void emit(void *pcm, unsigned rate, unsigned frames, uint64_t tag, uint64_t first, pcm_stats *s)
{
    struct timespec ts;
    if (clock_gettime(CLOCK_MONOTONIC, &ts) != 0) {
        stat_inc(s, T_SEND_SKIPPED);
        return;
    }
    unsigned char header[HEADER_BYTES] = {'B','T','P','C'};
    le(header + 4, 1, 2);
    le(header + 6, HEADER_BYTES, 2);
    le(header + 8, rate, 4);
    le(header + 12, 2, 2);
    le(header + 14, S16_LE, 2);
    le(header + 16, frames, 4);
    le(header + 20, (uint64_t)ts.tv_sec * UINT64_C(1000000000) + (uint64_t)ts.tv_nsec, 8);
    le(header + 28, session_nonce, 8);
    le(header + 36, tag, 8);
    le(header + 44, first, 8);
    struct iovec iov[] = {{header, sizeof(header)}, {pcm, frames * FRAME_BYTES}};
    struct msghdr msg = {.msg_iov = iov, .msg_iovlen = 2};
    int flags = MSG_DONTWAIT;
#ifdef MSG_NOSIGNAL
    flags |= MSG_NOSIGNAL;
#endif
    /* Single attempt; no userspace PCM copy or queue. Raw Linux syscall avoids
       a libc thread cancellation point while holding the control guard. */
#ifdef __APPLE__
    long n = sendmsg(tx, &msg, flags);
#else
    long n = syscall(SYS_sendmsg, tx, &msg, flags);
#endif
    stat_put(s, T_SEND_GEN, (uint32_t)tag);
    stat_inc(s, T_SEND_TRIED);
    if (n == (long)(HEADER_BYTES + frames * FRAME_BYTES)) {
        count(&sent);
        stat_inc(s, T_SENT);
    } else {
        stat_put(s, T_SEND_ERRNO, n < 0 ? (uint32_t)errno : 0);
        count(&transport_dropped);
        stat_inc(s, T_SEND_FAILED);
    }
}

long WRAP(snd_pcm_readi)(snd_pcm_t *pcm, void *buffer, unsigned long requested)
{
    int before = errno;
    read_fn original = resolve_snd_pcm_readi();
    pcm_stats *s = tee_stats();
    stat_inc(s, T_READ_CALL);
    if (!original) stat_inc(s, T_READ_MISSING);
    late(s, O_READ, original != NULL);
    uint64_t tag = 0, first;
    struct entry *e = pcm && active() && !atomic_load(&continuity_lost) ? track(pcm, &tag) : NULL;
    errno = before;
    if (!original) return -ENOSYS;
    long rc = original(pcm, buffer, requested);
    int after = errno;
    if (s && rc > 0) {
        stat_inc(s, T_READ_POS);
        stat_add(s, T_READ_FRAMES, bounded_frames((unsigned long)rc));
        if (e) {
            stat_inc(s, T_TRACKED_POS);
            stat_add(s, T_TRACKED_FRAMES, bounded_frames((unsigned long)rc));
        }
        if ((unsigned long)rc > requested) stat_inc(s, T_READ_INVALID);
    } else if (s && rc < 0) {
        stat_inc(s, T_READ_NEG);
        if (e) stat_inc(s, T_TRACKED_NEG);
    } else if (s) stat_inc(s, T_READ_ZERO);
    if (e && rc > 0 && (unsigned long)rc <= requested) {
        int eligible = 0;
        if (reserve_frames(e, tag, (unsigned long)rc, &first) && pthread_mutex_trylock(&guard) == 0) {
            if (atomic_load(&e->cursor) >> POSITION_BITS == tag && e->rate && !atomic_load(&continuity_lost)) {
                /* Retire under the guard without an ARM doubleword atomic-store
                   retry loop on the callback. The slot can now only count, not send. */
                if (!selected(pcm)) e->rate = 0;
                else if (buffer && (unsigned long)rc <= MAX_FRAMES) {
                    eligible = 1;
                    emit(buffer, e->rate, (unsigned)rc, tag, first, s);
                    /* sendmsg has consumed the original bytes (or dropped them).
                       Never let a transport failure reroute them to local playback.
                       Hold the same guard through the last buffer access. */
                    if (suppress_local) {
                        memset(buffer, 0, (size_t)rc * FRAME_BYTES);
                        stat_add(s, T_SUPPRESSED_FRAMES, (uint32_t)rc);
                    }
                }
            }
            pthread_mutex_unlock(&guard);
        }
        stat_inc(s, eligible ? T_SEND_ELIGIBLE : T_SEND_SKIPPED);
        if (s && atomic_load_explicit(&continuity_lost, memory_order_relaxed))
            stat_put(s, T_CONTINUITY_LOST, 1);
    }
    errno = after;
    return rc;
}

static int setup_socket(pcm_stats *s)
{
    const uid_t uid = geteuid();
    struct stat st;
#ifndef PCM_TEE_TEST
    if (stat("/run", &st) != 0 || !S_ISDIR(st.st_mode) || st.st_uid != 0 ||
        (st.st_mode & 0022)) { stat_put(s, T_SOCKET, 1); return -1; }
#endif
    if (lstat(SOCKET_DIR, &st) != 0 || !S_ISDIR(st.st_mode) || st.st_uid != uid ||
        (st.st_mode & 07777) != 0700) { stat_put(s, T_SOCKET, 1); return -1; }
    if (lstat(SOCKET_PATH, &st) != 0 || !S_ISSOCK(st.st_mode) || st.st_uid != uid ||
        (st.st_mode & 07777) != 0600) { stat_put(s, T_SOCKET, 2); return -1; }
    struct sockaddr_un peer = {.sun_family = AF_UNIX, .sun_path = SOCKET_PATH};
    int fd;
#ifdef __APPLE__
    fd = socket(AF_UNIX, SOCK_DGRAM, 0);
    if (fd < 0) { stat_put(s, T_SOCKET, 3); return -1; }
    const int nosig = 1, sendspace = 8192;
    if (setsockopt(fd, SOL_SOCKET, SO_SNDBUF, &sendspace, sizeof(sendspace)) != 0 || fcntl(fd, F_SETFD, FD_CLOEXEC) == -1 || fcntl(fd, F_SETFL, O_NONBLOCK) == -1 ||
        setsockopt(fd, SOL_SOCKET, SO_NOSIGPIPE, &nosig, sizeof(nosig)) != 0) {
        stat_put(s, T_SOCKET, 5);
        goto fail;
    }
#else
    fd = socket(AF_UNIX, SOCK_DGRAM | SOCK_CLOEXEC | SOCK_NONBLOCK, 0);
    if (fd < 0) { stat_put(s, T_SOCKET, 3); return -1; }
#endif
    if (connect(fd, (const struct sockaddr *)&peer, sizeof(peer)) == 0) return fd;
    stat_put(s, T_SOCKET, 4);
#ifdef __APPLE__
fail:
#endif
    close(fd);
    return -1;
}

static int resolve_config(read_fn read, params_fn params, control_fn close_pcm,
                          control_fn free_pcm, set_fn set_pcm, pcm_stats *s)
{
    pcm_name = (name_fn)LOOKUP(snd_pcm_name);
    hw_current = (params_fn)LOOKUP(snd_pcm_hw_params_current);
    size_fn size = (size_fn)LOOKUP(snd_pcm_hw_params_sizeof);
    hw_rate = (rate_fn)GETTER(snd_pcm_hw_params_get_rate);
    hw_channels = (channels_fn)GETTER(snd_pcm_hw_params_get_channels);
    hw_format = (format_fn)GETTER(snd_pcm_hw_params_get_format);
    if (!size || !pcm_name || !hw_current || !hw_rate || !hw_channels || !hw_format) {
        stat_put(s, T_CONFIG_REASON, 1);
        return 0;
    }
#ifndef __APPLE__
    /* No mixed interposers or multiple libasound instances in the active path.
       Selecting the exact pinned vendor provider remains a launch precondition. */
    const void *const fns[] = {(const void *)read, (const void *)params, (const void *)close_pcm,
        (const void *)free_pcm, (const void *)set_pcm, (const void *)pcm_name,
        (const void *)hw_current, (const void *)size, (const void *)hw_rate,
        (const void *)hw_channels, (const void *)hw_format};
    Dl_info provider, other;
    if (!dladdr(fns[0], &provider) || !provider.dli_fbase) goto wrong_provider;
    for (unsigned i = 1; i < sizeof(fns) / sizeof(*fns); ++i)
        if (!dladdr(fns[i], &other) || other.dli_fbase != provider.dli_fbase) goto wrong_provider;
#else
    (void)read; (void)params; (void)close_pcm; (void)free_pcm; (void)set_pcm;
#endif
    hw_size = size();
    if (hw_size > 0 && hw_size <= 1024) return 1;
    stat_put(s, T_CONFIG_REASON, 3);
    return 0;
#ifndef __APPLE__
wrong_provider:
    stat_put(s, T_CONFIG_REASON, 2);
    return 0;
#endif
}

/* Canonical unsigned decimal only; no fallback and no strtoull sign/locale rules. */
static uint64_t parse_session(const char *text)
{
    if (!text || *text < '1' || *text > '9') return 0;
    uint64_t n = 0;
    for (; *text; ++text) {
        if (*text < '0' || *text > '9') return 0;
        unsigned digit = (unsigned)(*text - '0');
        if (n > (UINT64_MAX - digit) / 10) return 0;
        n = n * 10 + digit;
    }
    return n;
}

static unsigned init_playback(pcm_stats *s, control_fn close_pcm)
{
    /* Warm pass-throughs even with stats off. If an original is only loaded
       later, lazy forwarding remains possible but its counters stay off. */
    open_fn open_pcm = resolve_snd_pcm_open();
    write_fn write_pcm = resolve_snd_pcm_writei();
    commit_fn commit_pcm = resolve_snd_pcm_mmap_commit();
    const char *enable = s ? getenv("BT_PCM_TEE_PLAYBACK_ROUTE") : NULL;
    if (!enable || strcmp(enable, "1") || !open_pcm) return 0;
    unsigned mask = P_OPEN;
#ifdef __APPLE__
    if (close_pcm && write_pcm) mask |= P_WRITEI;
    if (close_pcm && commit_pcm) mask |= P_COMMIT;
#else
    Dl_info provider, other;
    if (!close_pcm || !dladdr((const void *)open_pcm, &provider) || !provider.dli_fbase ||
        !dladdr((const void *)close_pcm, &other) || other.dli_fbase != provider.dli_fbase) return mask;
    if (write_pcm && dladdr((const void *)write_pcm, &other) && other.dli_fbase == provider.dli_fbase)
        mask |= P_WRITEI;
    if (commit_pcm && dladdr((const void *)commit_pcm, &other) && other.dli_fbase == provider.dli_fbase)
        mask |= P_COMMIT;
#endif
    return mask;
}

__attribute__((constructor)) static void initialize(void)
{
    int before = errno;
    pcm_stats *s = stat_map("BT_PCM_TEE_STATS", TEE_PARENT, TEE_PARENT_UID, TEE_LEAF, "tee.stats", TEE_MAGIC);
    read_fn read = resolve_snd_pcm_readi();
    params_fn params = resolve_snd_pcm_hw_params();
    control_fn close_pcm = resolve_snd_pcm_close();
    control_fn free_pcm = resolve_snd_pcm_hw_free();
    set_fn set_pcm = resolve_snd_pcm_set_params();
    playback_ready = init_playback(s, close_pcm);
    stat_put(s, T_PLAY_READY, playback_ready);
    original_mask = (read ? O_READ : 0) | (params ? O_PARAMS : 0) | (close_pcm ? O_CLOSE : 0) |
                    (free_pcm ? O_HW_FREE : 0) | (set_pcm ? O_SET : 0);
    stat_put(s, T_ORIGINALS, original_mask);
    const char *enable = getenv("BT_PCM_TEE_A2DP");
    unsigned status;
    if (!enable || strcmp(enable, "1")) status = T_DISABLED;
    else if (!(session_nonce = parse_session(getenv("BT_PCM_TEE_SESSION")))) status = T_BAD_SESSION;
    else if (original_mask != O_ALL) status = T_MISSING_ALSA;
    else if (!resolve_config(read, params, close_pcm, free_pcm, set_pcm, s)) status = T_BAD_CONFIG;
    else {
        const char *suppress = getenv("BT_PCM_TEE_SUPPRESS_LOCAL");
        suppress_local = suppress && strcmp(suppress, "1") == 0;
        owner_pid = getpid();
        tx = setup_socket(s);
        status = tx < 0 ? T_BAD_SOCKET : T_READY;
    }
    stat_put(s, ST_INIT, status);
    stat_put(s, T_SUPPRESS_READY, status == T_READY && suppress_local);
    if (s) {
        diag_pid = getpid();
        atomic_store_explicit(&diag, s, memory_order_release);
    }
    errno = before;
}
