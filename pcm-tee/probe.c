#include "fake.h"
#include <assert.h>
#include <errno.h>
#include <stdint.h>
#include <string.h>
#include <stdio.h>
#include <dlfcn.h>
#include <inttypes.h>
#include <limits.h>
static snd_pcm_t a = { .name = "bluetooth-capture", .next = {44100, 2, 2, 0} };
static unsigned char generated[4096];
static uint32_t counter(unsigned id);
static void apply(snd_pcm_t *p)
{
    unsigned n = fake_applies;
    errno = EDOM;
    int rc = snd_pcm_hw_params(p, (void *)(uintptr_t)2);
    assert(errno == (p->fail_apply ? EINVAL : EDOM));
    assert(rc == (p->fail_apply ? -EINVAL : 0) && fake_applies == n + 1);
}
static void read_frames(snd_pcm_t *p, long result, unsigned long requested, void *buf)
{
    unsigned n = fake_reads;
    fake_result = result;
    errno = EDOM;
    long rc = snd_pcm_readi(p, buf, requested);
    assert(errno == (result < 0 ? EPIPE : EDOM));
    assert(rc == result && fake_reads == n + 1);
}
static void check_read_bytes(snd_pcm_t *p, long result, unsigned long requested,
                             unsigned written, int silent)
{
    /* Unaligned destination with canaries before and after the returned frames. */
    unsigned char buf[4096 + 2];
    memset(buf, 0x5a, sizeof buf);
    read_frames(p, result, requested, buf + 1);
    assert(buf[0] == 0x5a);
    for (unsigned i = 0; i < written; ++i)
        assert(buf[i + 1] == (silent ? 0 : (unsigned char)(0x81 + i * 17)) &&
               "caller must receive the expected original bytes or digital silence");
    for (unsigned i = written + 1; i < sizeof buf; ++i) assert(buf[i] == 0x5a);
}
static void suppression_packet(int silent)
{
    apply(&a);
    check_read_bytes(&a, 2, 9, 8, silent);
}
static void close_pcm(int rc)
{
    a.close_rc = rc;
    unsigned n = fake_closes;
    errno = EDOM;
    assert(snd_pcm_close(&a) == rc && errno == EACCES && fake_closes == n + 1);
}
static void close_during_read(void) { close_pcm(0); apply(&a); }
static void lifecycle(void)
{
    apply(&a);
    read_frames(&a, 1, 1, generated);
    close_pcm(-EIO);
    read_frames(&a, 1, 1, generated); /* same address and same name, no verified config */
    apply(&a);
    close_pcm(0);
    read_frames(&a, 1, 1, generated);
    apply(&a);
    errno = EDOM;
    assert(snd_pcm_hw_free(&a) == 0 && errno == ENOTTY);
    read_frames(&a, 1, 1, generated);
    apply(&a);
    errno = EDOM;
    assert(snd_pcm_set_params(&a, 2, 3, 2, 48000, 0, 7) == -EIO && errno == EIO);
    read_frames(&a, 1, 1, generated);
    apply(&a);
    fake_during_read = close_during_read;
    read_frames(&a, 1, 1, generated);
    fake_during_read = NULL;
    read_frames(&a, 2, 2, generated);
}
#define POISON ((void *)(uintptr_t)1)
static void check_read_under_guard(void) { check_read_bytes(&a, 1, 1, 4, 0); }
static void suppression_exclusions(void)
{
    check_read_bytes(&a, 2, 9, 8, 0); /* no verified generation yet */
    snd_pcm_t other = a;
    other.name = "sco";
    apply(&other);
    check_read_bytes(&other, 2, 9, 8, 0);
    other.name = "mic";
    apply(&other);
    check_read_bytes(&other, 2, 9, 8, 0);
    a.next.channels = 1;
    apply(&a);
    check_read_bytes(&a, 2, 9, 8, 0);
    a.next.channels = 2;
    apply(&a);
    check_read_bytes(&a, -EPIPE, 9, 0, 0);
    check_read_bytes(&a, 0, 9, 0, 0);
    check_read_bytes(&a, 10, 9, 0, 0);
    check_read_bytes(&a, 1025, 1025, 0, 0);
    check_read_bytes(&a, LONG_MAX, ULONG_MAX, 0, 0);
    read_frames(&a, 1, 1, NULL);
    /* A read that crosses retirement/re-enrollment cannot mutate the buffer. */
    fake_during_read = close_during_read;
    check_read_bytes(&a, 1, 1, 4, 0);
    fake_during_read = NULL;
    /* No wait and no write when another config holds the verification guard. */
    snd_pcm_t b = a;
    fake_during_snapshot = check_read_under_guard;
    apply(&b);
    fake_during_snapshot = NULL;
    assert(counter(0) == 0 && counter(1) == 0);
}
static void rejection(void)
{
    read_frames(&a, 1, 1, POISON); /* never configured */
    const char *names[] = {"mic", "sco", "bluetooth-capture-more", "Bluetooth-capture", NULL};
    snd_pcm_t other = a;
    for (unsigned i = 0; i < sizeof(names) / sizeof(*names); ++i) {
        other.name = names[i];
        apply(&other);
        read_frames(&other, 1, 1, POISON);
    }
    apply(&a);
    a.name = "sco"; /* allowlist rechecked even with a cached configuration */
    read_frames(&a, 1, 1, POISON);
    a.name = "bluetooth-capture";
    read_frames(&a, 1, 1, POISON); /* name restored, still needs another verified apply */
    apply(&a);
    read_frames(&a, 0, 9, POISON);
    read_frames(&a, -EPIPE, 9, POISON);
    read_frames(&a, 10, 9, POISON);
    read_frames(&a, LONG_MAX, (unsigned long)LONG_MAX - 1, POISON);
    read_frames(&a, 1025, 1025, POISON);
    read_frames(&a, 1, 1, NULL);
    read_frames(&a, 2, 2, generated);
    const snd_pcm_hw_params_t invalid[] = {{44100,2,3,0}, {16000,2,2,0}, {48000,1,2,0}, {48000,2,2,-1}};
    for (unsigned i = 0; i < sizeof(invalid) / sizeof(*invalid); ++i) {
        a.next = invalid[i];
        apply(&a);
        read_frames(&a, 1, 1, POISON);
    }
    a.next = (snd_pcm_hw_params_t){48000,2,2,0};
    apply(&a);
    read_frames(&a, 3, 3, generated);
    a.fail_apply = 1;
    apply(&a);
    read_frames(&a, 1, 1, POISON);
    a.fail_apply = 0;
    apply(&a);
    a.fail_snapshot = 1;
    apply(&a);
    read_frames(&a, 1, 1, POISON);
    a.fail_snapshot = 0;
    apply(&a);
    a.fail_getters = 1;
    apply(&a);
    read_frames(&a, 1, 1, POISON);
    a.fail_getters = 0;
    a.next.rate = 44100;
    apply(&a);
    read_frames(&a, 1, 1, generated);
    assert(counter(0) == 3 && counter(1) == 0); /* No sendmsg attempt on poison cases. */
}
static uint32_t counter(unsigned id)
{
    uint32_t (*fn)(unsigned) = (uint32_t (*)(unsigned))dlsym(RTLD_DEFAULT, "bt_pcm_tee_counter_v1");
    assert(fn && "counter-only interface missing");
    return fn(id);
}
static void disabled(void)
{
    apply(&a);
    for (unsigned i = 0; i < 5000; ++i) read_frames(&a, 1, 1, POISON);
    assert(counter(0) == 0 && counter(1) == 0 && counter(2) == 0 && counter(99) == 0);
}
static void failed_first(void)
{
    snd_pcm_t other = a;
    other.name = "sco";
    apply(&other); /* outside the exact allowlist: does not consume a ticket */
    a.fail_apply = 1;
    apply(&a);     /* generation 1 is spent but never published */
    read_frames(&a, 1, 1, POISON);
    a.fail_apply = 0;
    apply(&a);
    read_frames(&a, 1, 1, generated);
    assert(counter(0) == 1 && counter(1) == 0);
}
static void free_during_apply(snd_pcm_t *p)
{
    errno = EDOM;
    assert(snd_pcm_hw_free(p) == 0 && errno == ENOTTY);
}
static void nested_free(unsigned rate)
{
    a.next.rate = rate;
    fake_during_apply = free_during_apply;
    apply(&a); /* success returned, but a nested hw_free retired the reservation */
    fake_during_apply = NULL;
    read_frames(&a, 1, 1, POISON);
    apply(&a);
    read_frames(&a, 1, 1, generated);
    assert(counter(0) == 1);
}
static void streams(void)
{
    snd_pcm_t b = a;
    b.next.rate = 48000;
    apply(&a);
    read_frames(&b, 1, 1, POISON);
    apply(&b);
    read_frames(&a, 1, 1, generated);
    read_frames(&b, 2, 2, generated);
    read_frames(&a, 1, 1, generated);
    apply(&a);
    read_frames(&a, 3, 3, generated);
}
static void read_under_guard(void) { read_frames(&a, 1, 1, POISON); }
static void contention(void)
{
    snd_pcm_t b = a;
    apply(&a);
    read_frames(&a, 1, 1, generated);
    fake_during_snapshot = read_under_guard;
    apply(&b);
    fake_during_snapshot = NULL;
    read_frames(&a, 2, 2, generated);
    assert(counter(0) == 2 && counter(1) == 0 && counter(2) == 0);
}
static void peer_closed(int silent)
{
    apply(&a);
    check_read_bytes(&a, 1, 1, 4, silent);
    puts("PAUSE");
    assert(fflush(stdout) == 0 && getchar() == 'x');
    for (unsigned i = 0; i < 20; ++i) check_read_bytes(&a, 1, 1, 4, silent);
    assert(counter(0) == 1 && counter(1) == 20);
}
static void slow(void)
{
    apply(&a);
    for (unsigned i = 0; i < 4000; ++i) read_frames(&a, 1, 1, generated);
    puts("PAUSE");
    assert(fflush(stdout) == 0 && getchar() == 'x');
    read_frames(&a, 1025, 1025, POISON); /* intentionally dropped but advances the cursor */
    read_frames(&a, 1, 1, generated);
    const uint32_t sent = counter(0), dropped = counter(1);
    assert(sent >= 2 && dropped > 0 && (sent + dropped == 4001) && counter(2) == 0);
    printf("%" PRIu32 " %" PRIu32 "\n", sent, dropped);
}
static void playback_routes(void)
{
    const char *names[] = {"bluetooth", "speakers", "default", "bluetooth:other", "unknown-capture"};
    for (unsigned i = 0; i < sizeof names / sizeof *names; ++i) {
        snd_pcm_t *p = NULL;
        errno = EDOM;
        assert(snd_pcm_open(&p, names[i], i == 4, 7) == 0 && errno == ENXIO && p);
        for (unsigned k = 0; k < 4; ++k) {
            const long result[] = {i + 1, 0, -EPIPE, 18};
            fake_result = result[k];
            errno = EDOM;
            assert(snd_pcm_writei(p, POISON, 13) == result[k] && errno == ENOTTY);
            fake_result = k == 0 ? (long)(i + 5) : result[k];
            errno = EDOM;
            assert(snd_pcm_mmap_commit(p, 11, 17) == fake_result && errno == ERANGE);
        }
        errno = EDOM;
        assert(snd_pcm_close(p) == 0 && errno == EACCES);
        snd_pcm_t *unchanged = p;
        errno = EDOM;
        assert(snd_pcm_open(&unchanged, names[i], 0, 9) == -ENOENT && errno == ENXIO && unchanged == p);
    }
}
int main(int argc, char **argv)
{
    assert(argc == 2);
    if (!strcmp(argv[1], "playback_routes")) playback_routes();
    else if (!strcmp(argv[1], "suppression_packet")) suppression_packet(1);
    else if (!strcmp(argv[1], "suppression_passthrough")) suppression_packet(0);
    else if (!strcmp(argv[1], "suppression_exclusions")) suppression_exclusions();
    else if (!strcmp(argv[1], "suppression_peer_closed")) peer_closed(1);
    else if (!strcmp(argv[1], "suppression_max")) {
        apply(&a);
        check_read_bytes(&a, 1024, ULONG_MAX, 4096, 1);
    }
    else if (!strcmp(argv[1], "lifecycle")) lifecycle();
    else if (!strcmp(argv[1], "rejection")) rejection();
    else if (!strcmp(argv[1], "slow")) slow();
    else if (!strcmp(argv[1], "streams")) streams();
    else if (!strcmp(argv[1], "disabled")) disabled();
    else if (!strcmp(argv[1], "failed_first")) failed_first();
    else if (!strcmp(argv[1], "nested_free")) nested_free(44100);
    else if (!strcmp(argv[1], "nested_free_48")) nested_free(48000);
    else if (!strcmp(argv[1], "contention")) contention();
    else if (!strcmp(argv[1], "peer_closed")) peer_closed(0);
    else if (!strcmp(argv[1], "max")) {
        apply(&a);
        read_frames(&a, 1024, 1024, generated);
    }
    else {
        assert(!strcmp(argv[1], "packet"));
        apply(&a);
        read_frames(&a, 2, 9, generated);
    }
    return 0;
}
