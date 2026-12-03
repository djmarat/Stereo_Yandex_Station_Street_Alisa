/* Explicit manual microphone state control. Unmute requires owner authorization.
 * EVIOCGSW after injection is logical input state, NOT electrical mic gating.
 * Not a Bluetooth daemon; unmute overwrites logical switch state. */
#include <linux/input.h>
#include <sys/ioctl.h>
#include <sys/stat.h>
#include <fcntl.h>
#include <unistd.h>
#include <stdio.h>
#include <stddef.h>
#include "mic-control-policy.h"
_Static_assert(sizeof(struct input_event)==sizeof(struct wire_event),"requires ARM32 input ABI");
_Static_assert(offsetof(struct input_event,type)==offsetof(struct wire_event,type),"type offset");
static int getstate(int fd) { unsigned char bits[8]={0}; int n=ioctl(fd,EVIOCGSW(sizeof(bits)),bits); return switch_state(bits,n); }
int main(int argc,char **argv) {
 int mode=argc==2?action(argv[1]):-1;
 if(mode<0){fputs("allowed: status | mute | unmute\n",stderr);return 2;}
 int fd=open("/dev/input/event0",(mode?O_RDWR:O_RDONLY)|O_NONBLOCK|O_CLOEXEC|O_NOFOLLOW);
 if(fd<0){perror("open");return 3;}
 struct stat st; char name[32]={0},phys[64]={0}; struct input_id id={0}; unsigned char caps[8]={0};
 if(fstat(fd,&st)||!S_ISCHR(st.st_mode)||
 ioctl(fd,EVIOCGNAME(sizeof(name)-1),name)<=0||strcmp(name,"gpio_keypad")||
 ioctl(fd,EVIOCGPHYS(sizeof(phys)-1),phys)<=0||strcmp(phys,"gpio_keypad/input0")||
 ioctl(fd,EVIOCGID,&id)||id.bustype!=0x10||id.vendor!=1||id.product!=1||id.version!=0x100||
 ioctl(fd,EVIOCGBIT(EV_SW,sizeof(caps)),caps)<2||!(caps[1]&0x40)) {
 fputs("identity check failed\n",stderr);close(fd);return 4; }
 int before=getstate(fd); if(before<0){fputs("unknown switch state\n",stderr);close(fd);return 5;}
 int desired=(mode==1);
 if(mode && before!=desired) {
 struct wire_event events[2]; make_event(events,desired);
 if(write(fd,events,sizeof(events))!=(ssize_t)sizeof(events)){fputs("injection incomplete; inspect state\n",stderr);close(fd);return 6;}
 }
 int after=getstate(fd); printf("before=%d after=%d action=%d\n",before,after,mode);
 close(fd);return after<0 || (mode&&after!=desired)?7:0;
}
