/* Linux-only loader-order fixture. No DT_NEEDED edge to fake ALSA. */
#define _GNU_SOURCE
#include "fake.h"
#include <assert.h>
#include <dlfcn.h>
#include <errno.h>
#include <stdint.h>

int main(void)
{
    void *(*lookup)(void *, const char *) = dlsym;
    int (*apply)(snd_pcm_t *, snd_pcm_hw_params_t *) = lookup(RTLD_DEFAULT, "snd_pcm_hw_params");
    long (*readi)(snd_pcm_t *, void *, unsigned long) = lookup(RTLD_DEFAULT, "snd_pcm_readi");
    assert(apply && readi && !lookup(RTLD_DEFAULT, "snd_pcm_name"));
    /* Fixture is absent when tee initializes, then loaded into global scope. */
    void *alsa = dlopen("/libfixture.armhf.so", RTLD_NOW | RTLD_GLOBAL);
    assert(alsa);
    long *result = lookup(alsa, "fake_result");
    unsigned *applies = lookup(alsa, "fake_applies"), *reads = lookup(alsa, "fake_reads");
    assert(result && applies && reads);
    snd_pcm_t pcm = {.name="bluetooth-capture", .next={48000, 2, 2, 0}};
    errno = EDOM;
    assert(apply(&pcm, (void *)(uintptr_t)2) == 0 && errno == EDOM && *applies == 1);
    unsigned char generated[4];
    *result = 1;
    errno = EDOM;
    assert(readi(&pcm, generated, 1) == 1 && errno == EDOM && *reads == 1);
    assert(generated[0] == 0x81);
    return 0;
}
