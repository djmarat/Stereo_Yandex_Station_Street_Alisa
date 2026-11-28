#define _GNU_SOURCE
#include <dlfcn.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
int main(void) {
 const char *mac=getenv("STEREO_PEER_MAC");
 if(!mac||strlen(mac)!=17||!strcmp(mac,"02:00:00:00:00:30"))return 64;
 for(unsigned i=0;i<17;i++) {
  if(i%3==2 ? mac[i]!=':' : !strchr("0123456789ABCDEF",mac[i]))return 64;
 }
 char capture[64];
 snprintf(capture,sizeof(capture),"bluealsa:DEV=%s,PROFILE=a2dp",mac);
 void *h=dlopen("/usr/lib/libasound.so.2",RTLD_NOW|RTLD_GLOBAL); if(!h)return 70;
 int(*update)(void)=dlsym(h,"snd_config_update");
 int(*search)(void*,const char*,void**)=dlsym(h,"snd_config_search");
 int(*getstr)(void*,const char**)=dlsym(h,"snd_config_get_string");
 int(*getint)(void*,long*)=dlsym(h,"snd_config_get_integer");
 void **root=dlsym(h,"snd_config");
 if(!update||!search||!getstr||!getint||!root||update()<0)return 71;
 const char *keys[]={"pcm.bluetooth-capture.type","pcm.bluetooth-capture.slave.pcm","pcm.default.type","pcm.default.slave.pcm","pcm.bluetooth.type","pcm.bluetooth.slave.pcm"};
 const char *values[]={"route",capture,"route","speakers","route","speakers"};
 for(unsigned i=0;i<sizeof(keys)/sizeof(*keys);i++){
  void *n=0; const char *s=0;
  if(search(*root,keys[i],&n)<0||getstr(n,&s)<0||!s||strcmp(s,values[i])) {printf("string_mismatch=%u\n",i);return 72;}
 }
 const char *ikeys[]={"pcm.default.slave.channels","pcm.default.ttable.0.0","pcm.default.ttable.1.1","pcm.bluetooth.slave.channels","pcm.bluetooth.ttable.0.0","pcm.bluetooth.ttable.1.1"};
 const long ivals[]={2,0,0,2,0,0};
 for(unsigned i=0;i<sizeof(ikeys)/sizeof(*ikeys);i++){
  void *n=0; long v=-1;
  if(search(*root,ikeys[i],&n)<0||getint(n,&v)<0||v!=ivals[i]) {printf("integer_mismatch=%u\n",i);return 73;}
 }
 puts("a2dp_pin_and_clocked_silent_outputs_verified=1"); return 0;
}
