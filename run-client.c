#define _GNU_SOURCE
#include <unistd.h>
#include <sys/prctl.h>
#include <sys/resource.h>
#include <grp.h>
#include <stdlib.h>
#include <stdio.h>
#include <string.h>
int main(int argc,char **argv){
 const char *exe="/run/street-stereo-runtime-v1/snapclient";
 if(argc<2 || getuid()!=0 || geteuid()!=0) return 64;
 int identity=argc==2 && !strcmp(argv[1],"--identity");
 if(!identity && strcmp(argv[1],"--")) return 64;
 gid_t g=29; struct rlimit core={0,0};
 if(setrlimit(RLIMIT_CORE,&core) || setgroups(1,&g) || setresgid(g,g,g) || setresuid(48261,48261,48261) || prctl(PR_SET_NO_NEW_PRIVS,1,0,0,0)) return 77;
 uid_t u1,u2,u3; gid_t g1,g2,g3,gs[2];
 if(getresuid(&u1,&u2,&u3)||getresgid(&g1,&g2,&g3)||u1!=48261||u2!=48261||u3!=48261||g1!=29||g2!=29||g3!=29||getgroups(2,gs)!=1||gs[0]!=29) return 78;
 if(identity){puts("uid=48261 gid=29 groups=29 no_new_privs=1");return 0;}
 if(unsetenv("LD_PRELOAD") || setenv("LD_LIBRARY_PATH","/run/street-stereo-runtime-v1/lib",1) || setenv("HOME","/nonexistent",1) || setenv("OMP_NUM_THREADS","1",1)) return 79;
 argv[1]=(char *)exe; execv(exe,argv+1); perror("snapclient exec");return 126;
}
