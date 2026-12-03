#include <stdint.h>
#include <string.h>
struct wire_event { int32_t sec,usec; uint16_t type,code; int32_t value; };
static int action(const char *s) { return !strcmp(s,"status")?0:!strcmp(s,"mute")?1:!strcmp(s,"unmute")?2:-1; }
static int switch_state(const unsigned char *b,int n) { return n<2?-1:!!(b[1]&0x40); }
static void make_event(struct wire_event e[2],int muted) { memset(e,0,2*sizeof(*e)); e[0].type=5;e[0].code=14;e[0].value=!!muted; }
