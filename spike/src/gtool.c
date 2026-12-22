// Guest side without display libraries: clock sync, frame source for the transport test.
#include "common.h"
static void*sync_conn(void*p){int c=(int)(long)p;s64 x;while(!rd(c,&x,8)){x=now_ns();if(wr(c,&x,8))break;}close(c);return 0;}
static void syncd(void){int s=vs_listen(P_SYNC);for(;;){int c=accept(s,0,0);if(c<0)continue;pthread_t t;pthread_create(&t,0,sync_conn,(void*)(long)c);pthread_detach(t);}}
struct req{u32 bytes,fps,count,shm;};
u8*shm_map(size_t*len);
static void xfer(void){int s=vs_listen(P_XFER);size_t sl=0;u8*shm=0;
  for(;;){int c=accept(s,0,0);struct req q;if(c<0||rd(c,&q,sizeof q)){close(c);continue;}
    if(q.shm&&!shm)shm=shm_map(&sl);
    u8*src=aligned_alloc(4096,(q.bytes+8191)&~4095);for(u32 i=0;i<q.bytes;i++)src[i]=i*31;
    s64 t=now_ns(),step=q.fps?1000000000LL/q.fps:0;u32 slots=q.bytes?sl/((q.bytes+4095)&~4095):1;if(slots>4)slots=4;
    for(u32 i=0;i<q.count;i++){if(step){t+=step;s64 d=t-now_ns();if(d>0){struct timespec ts={d/1000000000,d%1000000000};nanosleep(&ts,0);}else if(d<-step)t=now_ns();}
      struct frame f={.magic=F_MAGIC,.kind=q.shm?K_SHM:K_RAW,.len=q.bytes,.seq=i,.t_cap=now_ns()};src[0]=i;
      if(q.shm){f.slot=i%slots;memcpy(shm+(size_t)f.slot*((q.bytes+4095)&~4095),src,q.bytes);__sync_synchronize();f.t_send=now_ns();if(wr(c,&f,sizeof f))break;}
      else{f.t_send=now_ns();if(wr(c,&f,sizeof f)||wr(c,src,q.bytes))break;}}
    char x;read(c,&x,1);close(c);free(src);}}
int main(int c,char**v){if(c>1&&!strcmp(v[1],"xfer"))xfer();else syncd();}
