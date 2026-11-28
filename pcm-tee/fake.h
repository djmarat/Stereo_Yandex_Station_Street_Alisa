#ifndef TEE_FAKE_H
#define TEE_FAKE_H
#include <stddef.h>
typedef struct snd_pcm snd_pcm_t;
typedef struct snd_pcm_hw_params snd_pcm_hw_params_t;
struct snd_pcm_hw_params { unsigned rate, channels; int format, direction; };
struct snd_pcm {
    const char *name;
    struct snd_pcm_hw_params next, current;
    int fail_apply, fail_snapshot, fail_getters, close_rc;
};
extern _Thread_local long fake_result;
extern _Thread_local unsigned fake_reads;
extern _Thread_local unsigned fake_applies, fake_closes;
extern _Thread_local void (*fake_during_read)(void);
extern _Thread_local void (*fake_during_snapshot)(void);
extern _Thread_local void (*fake_during_apply)(snd_pcm_t *);
long snd_pcm_readi(snd_pcm_t *, void *, unsigned long);
int snd_pcm_open(snd_pcm_t **, const char *, int, int);
long snd_pcm_writei(snd_pcm_t *, const void *, unsigned long);
long snd_pcm_mmap_commit(snd_pcm_t *, unsigned long, unsigned long);
int snd_pcm_hw_params(snd_pcm_t *, snd_pcm_hw_params_t *);
int snd_pcm_close(snd_pcm_t *);
int snd_pcm_hw_free(snd_pcm_t *);
int snd_pcm_set_params(snd_pcm_t *, int, int, unsigned, unsigned, int, unsigned);
#endif
