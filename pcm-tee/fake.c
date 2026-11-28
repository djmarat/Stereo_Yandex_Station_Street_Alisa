#include "fake.h"
#include <assert.h>
#include <errno.h>
#include <stdint.h>
#include <stdlib.h>
_Thread_local long fake_result;
_Thread_local unsigned fake_reads, fake_applies, fake_closes;
_Thread_local void (*fake_during_read)(void);
_Thread_local void (*fake_during_snapshot)(void);
_Thread_local void (*fake_during_apply)(snd_pcm_t *);
static _Thread_local snd_pcm_t fake_opened;
int snd_pcm_open(snd_pcm_t **out, const char *name, int stream, int mode)
{
    assert(out && name && (stream == 0 || stream == 1) && errno == EDOM);
    errno = ENXIO;
    if (mode == 9) return -ENOENT; /* Deliberately leave *out untouched. */
    assert(mode == 7);
    *out = &fake_opened;
    return 0;
}
long snd_pcm_writei(snd_pcm_t *p, const void *buffer, unsigned long frames)
{
    assert(p == &fake_opened && buffer == (void *)(uintptr_t)1 && frames == 13 && errno == EDOM);
    errno = ENOTTY;
    return fake_result;
}
long snd_pcm_mmap_commit(snd_pcm_t *p, unsigned long offset, unsigned long frames)
{
    assert(p == &fake_opened && offset == 11 && frames == 17 && errno == EDOM);
    errno = ERANGE;
    return fake_result;
}
long snd_pcm_readi(snd_pcm_t *p, void *out, unsigned long n)
{
    assert(p && errno == EDOM);
    ++fake_reads;
    if ((uintptr_t)out > 1 && fake_result > 0 && (unsigned long)fake_result <= n && fake_result <= 1024)
        for (unsigned i = 0; i < (unsigned)fake_result * 4; ++i)
            ((unsigned char *)out)[i] = (unsigned char)(0x81 + i * 17);
    if (fake_during_read) fake_during_read();
    errno = fake_result < 0 ? EPIPE : EDOM;
    return fake_result;
}
const char *snd_pcm_name(snd_pcm_t *p) { assert(p); errno = EBUSY; return p->name; }
int snd_pcm_hw_params(snd_pcm_t *p, snd_pcm_hw_params_t *req)
{
    assert((uintptr_t)req == 2 && errno == EDOM);
    ++fake_applies;
    if (fake_during_apply) fake_during_apply(p);
    p->current = p->next;
    errno = p->fail_apply ? EINVAL : EDOM;
    return p->fail_apply ? -EINVAL : 0;
}
size_t snd_pcm_hw_params_sizeof(void) { return sizeof(snd_pcm_hw_params_t); }
int snd_pcm_hw_params_current(snd_pcm_t *p, snd_pcm_hw_params_t *out)
{
    assert(!getenv("FAKE_FORBID_SNAPSHOT"));
    errno = EIO;
    if (fake_during_snapshot) fake_during_snapshot();
    if (p->fail_snapshot) return -EIO;
    *out = p->current;
    if (p->fail_getters) out->direction = 17;
    return 0;
}
int snd_pcm_close(snd_pcm_t *p)
{
    assert(errno == EDOM);
    ++fake_closes;
    errno = EACCES;
    return p->close_rc;
}
int snd_pcm_hw_free(snd_pcm_t *p) { (void)p; assert(errno == EDOM); errno = ENOTTY; return 0; }
int snd_pcm_set_params(snd_pcm_t *p, int format, int access, unsigned channels,
                       unsigned rate, int resample, unsigned latency)
{
    assert(p && format == 2 && access == 3 && channels == 2 && rate == 48000 && resample == 0 && latency == 7 && errno == EDOM);
    errno = EIO;
    return -EIO;
}
int fixture_rate(const snd_pcm_hw_params_t *p, unsigned *r, int *d)
{ if (p->direction == 17) return -EIO; *r = p->rate; *d = p->direction; return 0; }
int fixture_channels(const snd_pcm_hw_params_t *p, unsigned *c) { *c = p->channels; return 0; }
int fixture_format(const snd_pcm_hw_params_t *p, int *f) { *f = p->format; return 0; }
#ifdef __APPLE__
int snd_pcm_hw_params_get_rate(const snd_pcm_hw_params_t *p, unsigned *r, int *d) { return fixture_rate(p,r,d); }
int snd_pcm_hw_params_get_channels(const snd_pcm_hw_params_t *p, unsigned *c) { return fixture_channels(p,c); }
int snd_pcm_hw_params_get_format(const snd_pcm_hw_params_t *p, int *f) { return fixture_format(p,f); }
#else
__asm__(".symver fixture_rate,snd_pcm_hw_params_get_rate@@ALSA_0.9.0rc4");
__asm__(".symver fixture_channels,snd_pcm_hw_params_get_channels@@ALSA_0.9.0rc4");
__asm__(".symver fixture_format,snd_pcm_hw_params_get_format@@ALSA_0.9.0rc4");
/* Legacy value-return ABI: rate also takes a direction pointer, NOT a rate output. */
int legacy_rate(const snd_pcm_hw_params_t *p, int *dir)
{ if (dir) *dir = p->direction; return p->rate; }
int legacy_channels(const snd_pcm_hw_params_t *p) { return p->channels; }
int legacy_format(const snd_pcm_hw_params_t *p) { return p->format; }
__asm__(".symver legacy_rate,snd_pcm_hw_params_get_rate@ALSA_0.9");
__asm__(".symver legacy_channels,snd_pcm_hw_params_get_channels@ALSA_0.9");
__asm__(".symver legacy_format,snd_pcm_hw_params_get_format@ALSA_0.9");
#endif
