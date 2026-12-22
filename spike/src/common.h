// Shared by the guest and host programs of the driver spike.
#pragma once
#define _GNU_SOURCE
#include <errno.h>
#include <fcntl.h>
#include <math.h>
#include <poll.h>
#include <pthread.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/mman.h>
#include <sys/socket.h>
#include <sys/un.h>
#include <time.h>
#include <signal.h>
#include <unistd.h>
#include <linux/vm_sockets.h>

typedef uint64_t u64; typedef uint32_t u32; typedef int64_t s64; typedef uint8_t u8;
#define P_EXEC 5001
#define P_SYNC 5000
#define P_XFER 5002
#define P_SCREEN 5003
#define P_INPUT 5004
#define P_APPLOG 5005
#define P_AUDIO 5006
#define P_VNC 5900

// CLOCK_MONOTONIC_RAW: not slewed by NTP on the host, so guest and host differ by an offset only.
static inline s64 now_ns(void){struct timespec t;clock_gettime(CLOCK_MONOTONIC_RAW,&t);return t.tv_sec*1000000000LL+t.tv_nsec;}
static inline void die(const char*m){perror(m);exit(1);}
static inline int rd(int f,void*b,size_t n){u8*p=b;while(n){ssize_t r=read(f,p,n);if(r<0&&errno==EINTR)continue;if(r<=0)return -1;p+=r;n-=r;}return 0;}
static inline int wr(int f,const void*b,size_t n){const u8*p=b;while(n){ssize_t r=write(f,p,n);if(r<0&&errno==EINTR)continue;if(r<=0)return -1;p+=r;n-=r;}return 0;}

// One message on the screen channel: a damaged rectangle, or a whole encoded frame.
struct frame{u32 magic,kind;u32 x,y,w,h;u32 len,slot;s64 t_cap;s64 t_send;u64 seq;};
#define F_MAGIC 0x46524d31
enum{K_RAW=0,K_SHM=1,K_VIDEO=2};
// One input event, host to guest.
struct inev{u32 type;s64 t_send;float x,y;u32 code,state,actor,seq;};
enum{I_MOVE=0,I_BTN=1,I_KEY=2};
// What the app under test logs: an event it received.
struct applog{u32 type,seq;s64 t_recv;float x,y;};

static inline int vs_listen(u32 port){
  int s=socket(AF_VSOCK,SOCK_STREAM|SOCK_CLOEXEC,0);if(s<0)die("vsock");
  struct sockaddr_vm a={.svm_family=AF_VSOCK,.svm_port=port,.svm_cid=VMADDR_CID_ANY};
  int o=1;setsockopt(s,SOL_SOCKET,SO_REUSEADDR,&o,sizeof o);
  if(bind(s,(void*)&a,sizeof a))die("bind vsock");if(listen(s,8))die("listen");return s;}
// The hybrid vsock of Firecracker and Cloud Hypervisor: CONNECT <port> on the VMM's Unix socket.
static inline int vm_try(const char*uds,u32 port){
  int s=socket(AF_UNIX,SOCK_STREAM|SOCK_CLOEXEC,0);struct sockaddr_un a={.sun_family=AF_UNIX};
  snprintf(a.sun_path,sizeof a.sun_path,"%s",uds);
  if(connect(s,(void*)&a,sizeof a)){close(s);return -1;}
  char b[64];int n=snprintf(b,sizeof b,"CONNECT %u\n",port);if(wr(s,b,n)){close(s);return -1;}
  int i=0;while(i<63){if(read(s,b+i,1)!=1){close(s);return -1;}if(b[i++]=='\n')break;}
  if(strncmp(b,"OK",2)){close(s);return -1;}return s;}
static inline int vm_dial(const char*uds,u32 port){for(int i=0;i<200;i++){int s=vm_try(uds,port);if(s>=0)return s;usleep(50000);}fprintf(stderr,"dial %s:%u failed\n",uds,port);exit(1);}
// guest clock minus host clock, from the ping with the smallest round trip.
static inline s64 clock_offset(const char*uds,s64*err){int s=vm_dial(uds,P_SYNC);s64 best=1LL<<60,off=0;
  for(int i=0;i<3000;i++){s64 a=now_ns(),g;if(wr(s,&a,8)||rd(s,&g,8))break;s64 b=now_ns();if(b-a<best){best=b-a;off=g-(a+b)/2;}}
  close(s);if(err)*err=best/2;return off;}

struct samples{double*v;size_t n,cap;};
static inline void add(struct samples*s,double v){if(s->n==s->cap){s->cap=s->cap?s->cap*2:4096;s->v=realloc(s->v,s->cap*sizeof(double));}s->v[s->n++]=v;}
static inline int cmpd(const void*a,const void*b){double x=*(double*)a,y=*(double*)b;return x<y?-1:x>y;}
static inline double pct(struct samples*s,double p){if(!s->n)return NAN;size_t i=(size_t)ceil(p/100*s->n);if(i)i--;if(i>=s->n)i=s->n-1;return s->v[i];}
// Prints one result line in milliseconds, the values given in nanoseconds.
static inline void report(const char*name,struct samples*s){qsort(s->v,s->n,sizeof(double),cmpd);
  printf("%s n=%zu p50=%.3f p90=%.3f p99=%.3f max=%.3f min=%.3f ms\n",name,s->n,pct(s,50)/1e6,pct(s,90)/1e6,pct(s,99)/1e6,s->n?s->v[s->n-1]/1e6:NAN,s->n?s->v[0]/1e6:NAN);fflush(stdout);}

// The app writes a 64-bit time into its window as 32x2 black or white cells of 16 px at SX,SY.
#define SX 64
#define SY 64
#define CELL 16
static inline void strip_draw(u32*px,int stride_px,u64 v){ // px points at the strip's origin
  for(int b=0;b<64;b++){u32 c=(v>>b)&1?0xffffffff:0xff000000;int cx=(b%32)*CELL,cy=(b/32)*CELL;
    for(int y=0;y<CELL;y++)for(int x=0;x<CELL;x++)px[(cy+y)*stride_px+cx+x]=c;}}
static inline u64 strip_read(const u8*img,int stride,int bpp){ // img points at the strip's origin
  u64 v=0;for(int b=0;b<64;b++){int x=(b%32)*CELL+CELL/2,y=(b/32)*CELL+CELL/2;if(img[y*stride+x*bpp+(bpp==4)]>127)v|=1ULL<<b;}return v;}
