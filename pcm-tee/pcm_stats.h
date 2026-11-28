#ifndef STREET_PCM_STATS_H
#define STREET_PCM_STATS_H

#include <fcntl.h>
#include <stdatomic.h>
#include <stdint.h>
#include <stdlib.h>
#include <string.h>
#include <sys/mman.h>
#include <sys/stat.h>
#include <unistd.h>

/* Private fixed-width v1 ABI. Both production targets are little endian. */
enum { ST_MAGIC, ST_LOSS, ST_INIT, ST_WORDS = 64 };
enum { TEE_MAGIC = 0x31544554, BRIDGE_MAGIC = 0x31475242 };
typedef struct { _Atomic uint32_t w[ST_WORDS]; } pcm_stats;
_Static_assert(sizeof(pcm_stats) == 256, "stats ABI");
_Static_assert(__atomic_always_lock_free(4, 0), "stats require native 32-bit atomics");

static inline void stat_put(pcm_stats *s, unsigned i, uint32_t n)
{
    if (s) atomic_store_explicit(&s->w[i], n, memory_order_relaxed);
}

static __attribute__((noinline)) void stat_update(pcm_stats *s, unsigned i, uint32_t n, int bits)
{
    _Atomic uint32_t *w = &s->w[i];
    uint32_t old = atomic_load_explicit(w, memory_order_relaxed);
    for (unsigned j = 0; j < 4; ++j) {
        uint32_t val = bits ? old | n : n > UINT32_MAX - old ? UINT32_MAX : old + n;
        if (val == old || atomic_compare_exchange_weak_explicit(w, &old, val,
                memory_order_relaxed, memory_order_relaxed)) return;
    }
    stat_put(s, ST_LOSS, 1);
}

static inline void stat_add(pcm_stats *s, unsigned i, uint32_t n) { if (s) stat_update(s, i, n, 0); }
static inline void stat_inc(pcm_stats *s, unsigned i) { stat_add(s, i, 1); }

/* Startup only. Never create, grow, chmod, replace or reset a file. Caller
   provisions a fresh fully backed file in a trusted private runtime dir. */
static inline pcm_stats *stat_map(const char *env, const char *parent, uid_t parent_uid,
                                 const char *leaf, const char *name, uint32_t magic)
{
    const char *enable = getenv(env);
    if (!enable || strcmp(enable, "1")) return NULL;
    int root = open(parent, O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC);
    if (root < 0) return NULL;
    uid_t uid = geteuid();
    struct stat st, leaf_stat;
    int d = -1, fd = -1;
    if (!fstat(root, &st) && st.st_uid == parent_uid && !(st.st_mode & 0022))
        d = openat(root, leaf, O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC);
    close(root);
    if (d < 0) return NULL;
    if (!fstat(d, &st) && st.st_uid == uid && (st.st_mode & 07777) == 0700 &&
        !fstatat(d, name, &leaf_stat, AT_SYMLINK_NOFOLLOW) && S_ISREG(leaf_stat.st_mode))
        fd = openat(d, name, O_RDWR | O_NOFOLLOW | O_CLOEXEC | O_NONBLOCK);
    close(d);
    if (fd < 0) return NULL;
    void *map = MAP_FAILED;
    if (!fstat(fd, &st) && st.st_dev == leaf_stat.st_dev && st.st_ino == leaf_stat.st_ino &&
        S_ISREG(st.st_mode) && st.st_uid == uid && st.st_nlink == 1 &&
        (st.st_mode & 07777) == 0600 && st.st_size == (off_t)sizeof(pcm_stats) && st.st_blocks > 0)
        map = mmap(NULL, sizeof(pcm_stats), PROT_READ | PROT_WRITE, MAP_SHARED, fd, 0);
    close(fd);
    if (map == MAP_FAILED) return NULL;
    pcm_stats *s = map;
    for (unsigned i = 0; i < ST_WORDS; ++i)
        if (atomic_load_explicit(&s->w[i], memory_order_relaxed)) goto reject;
    uint32_t blank = 0;
    if (atomic_compare_exchange_strong_explicit(&s->w[ST_MAGIC], &blank, magic,
            memory_order_relaxed, memory_order_relaxed)) return s;
reject:
    munmap(s, sizeof(*s));
    return NULL;
}

#endif
