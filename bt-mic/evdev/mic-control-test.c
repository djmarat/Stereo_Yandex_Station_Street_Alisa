#include <assert.h>
#include "mic-control-policy.h"
int main(void){
 assert(action("status")==0);assert(action("mute")==1);assert(action("unmute")==2);assert(action("toggle")==-1);
 struct wire_event e[2]; make_event(e,1);assert(sizeof(e)==32);assert(e[0].type==5&&e[0].code==14&&e[0].value==1);assert(e[1].type==0&&e[1].value==0);
 make_event(e,0);assert(e[0].type==5&&e[0].code==14&&e[0].value==0);assert(e[1].type==0&&e[1].code==0&&e[1].value==0);
 assert(switch_state((unsigned char[]){0,0x40},2)==1);assert(switch_state((unsigned char[]){0,0},2)==0);assert(switch_state((unsigned char[]){0},1)==-1);
 return 0;
}
