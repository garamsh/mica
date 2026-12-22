// Host side of every measurement. Prints one line per figure; all latencies in milliseconds.
#include "common.h"
#include <libavcodec/avcodec.h>
#include <libswscale/swscale.h>
static const char*uds;static u8*shm;static size_t shml;static u8*fb;static int FW=1920,FH=1080;static s64 off;static u64 rxb,rxf;static struct samples dcap,dsend;
static AVCodecContext*dc;static AVFrame*df;static AVPacket*dp;
static void mapshm(const char*f){int d=open(f,O_RDWR);off_t n=lseek(d,0,SEEK_END);const char*o=getenv("SHM_OFF");size_t so=o?strtoull(o,0,0):0;shml=n-so;if(getenv("SHM_LEN"))shml=strtoull(getenv("SHM_LEN"),0,0);shm=mmap(0,shml,3,MAP_SHARED,d,so);if(shm==MAP_FAILED)die("shm");}
static u32 rs(void){return (u32)(rand());}
static void slp(double ms){struct timespec t={(time_t)(ms/1000),(long)(fmod(ms,1000)*1e6)};nanosleep(&t,0);}
static int dial_exec(void){return vm_dial(uds,P_EXEC);}
static int do_exec(const char*cmd){int s=dial_exec();size_t n=strlen(cmd);char*b=malloc(n+64);n=sprintf(b,"%s\nexit $?\n",cmd);wr(s,b,n);char o[65536];ssize_t r;while((r=read(s,o,sizeof o))>0)fwrite(o,1,r,stdout);fflush(stdout);close(s);return 0;}
struct req{u32 bytes,fps,count,shm;};
static void xfer(int ac,char**a){struct req q={atoi(a[0]),atoi(a[1]),atoi(a[2]),ac>3};if(ac>3)mapshm(a[3]);s64 err;off=clock_offset(uds,&err);int s=vm_dial(uds,P_XFER);wr(s,&q,sizeof q);u8*b=malloc(q.bytes+1);struct samples l={0},n={0};s64 t0=0,t1=0;size_t st=(q.bytes+4095)&~4095;u32 got=0;
  for(u32 i=0;i<q.count;i++){struct frame f;if(rd(s,&f,sizeof f)||f.magic!=F_MAGIC)break;s64 h=now_ns();if(q.shm)memcpy(b,shm+f.slot*st,q.bytes);else if(rd(s,b,q.bytes))break;t1=now_ns();if(!i)t0=t1;got++;if(i>=5){add(&l,t1-(f.t_cap-off));add(&n,h-(f.t_cap-off));}if(b[0]!=(u8)i)printf("BAD frame %u\n",i);}
  close(s);char nm[128];snprintf(nm,sizeof nm,"xfer %s bytes=%u fps=%u got=%.1ffps %.0fMB/s syncerr=%.3fms",q.shm?"shm":"vsock",q.bytes,q.fps,(got-1)/((t1-t0)/1e9),(double)q.bytes*(got-1)/((t1-t0)/1e3),err/1e6);report(nm,&l);if(q.shm)report("  header only",&n);}
// Reads one frame of the screen driver into fb. Returns 1 when it may hold the strip.
static int get(int s){struct frame f;if(rd(s,&f,sizeof f)||f.magic!=F_MAGIC)return -1;static u8*b;static size_t cap;if(f.len>64<<20)return -1;if(f.len+64>cap){cap=f.len+64;b=realloc(b,cap);}
  if(f.kind!=K_VIDEO&&(f.x+f.w>(u32)FW||f.y+f.h>(u32)FH||f.len!=f.w*f.h*4)){fprintf(stderr,"bad rect\n");return -1;}
  if(f.kind==K_SHM){const u8*p=shm+(size_t)(f.slot%4)*(shml/4);for(u32 y=0;y<f.h;y++)memcpy(fb+((size_t)(f.y+y)*FW+f.x)*4,p+(size_t)y*f.w*4,f.w*4);rxb+=f.len;}
  else{if(rd(s,b,f.len))return -1;rxb+=f.len;if(f.kind==K_RAW)for(u32 y=0;y<f.h;y++)memcpy(fb+((size_t)(f.y+y)*FW+f.x)*4,b+(size_t)y*f.w*4,f.w*4);
    else{memset(b+f.len,0,64);dp->data=b;dp->size=f.len;if(avcodec_send_packet(dc,dp)||avcodec_receive_frame(dc,df))return 0;for(int y=0;y<CELL*2;y++)for(int x=0;x<CELL*32;x++)fb[((size_t)(SY+y)*FW+SX+x)*4+1]=df->data[0][(SY+y)*df->linesize[0]+SX+x];}}
  s64 h=now_ns()+off;rxf++;add(&dcap,h-f.t_cap);add(&dsend,h-f.t_send);return f.x<=SX&&f.y<=SY&&f.x+f.w>=SX+CELL*32&&f.y+f.h>=SY+CELL*2;}
static u64 strip(void){return strip_read(fb+((size_t)SY*FW+SX)*4,FW*4,4);}
// ---- RFB 3.8 client, raw encoding, against x11vnc
static int vs;static void vreq(int inc){u8 m[10]={3,inc,0,0,0,0,FW>>8,FW&255,FH>>8,FH&255};wr(vs,m,10);}
static void vopen(void){vs=vm_dial(uds,P_VNC);char v[13];rd(vs,v,12);wr(vs,"RFB 003.008\n",12);u8 n,t[16];rd(vs,&n,1);rd(vs,t,n);u8 one=1;wr(vs,&one,1);u32 r;rd(vs,&r,4);wr(vs,&one,1);u8 si[24];rd(vs,si,24);u32 nl=__builtin_bswap32(*(u32*)(si+20));char nm[256];rd(vs,nm,nl);FW=si[0]<<8|si[1];FH=si[2]<<8|si[3];
  u8 pf[20]={0,0,0,0,32,24,0,1,0,255,0,255,0,255,16,8,0};wr(vs,pf,20);u8 en[8]={2,0,0,1,0,0,0,0};wr(vs,en,8);}
static int vget(void){int hit=0;u8 t;for(;;){if(rd(vs,&t,1))return -1;if(t==0)break;if(t==2)continue;if(t==3){u8 h[7];rd(vs,h,7);u32 n=__builtin_bswap32(*(u32*)(h+3));while(n--)rd(vs,&t,1);continue;}if(t==1){u8 h[5];rd(vs,h,5);u32 n=(h[3]<<8|h[4])*6;while(n--)rd(vs,&t,1);continue;}return -1;}
  u8 h[3];rd(vs,h,3);int n=h[1]<<8|h[2];while(n--){u8 r[12];if(rd(vs,r,12))return -1;int x=r[0]<<8|r[1],y=r[2]<<8|r[3],w=r[4]<<8|r[5],hh=r[6]<<8|r[7];for(int i=0;i<hh;i++)if(rd(vs,fb+((size_t)(y+i)*FW+x)*4,w*4))return -1;rxb+=(u64)w*hh*4;if(x<SX+CELL*32&&x+w>SX&&y<SY+CELL*2&&y+hh>SY)hit=1;}rxf++;return hit;}
static void vptr(int x,int y,int b){u8 m[6]={5,b,x>>8,x,y>>8,y};wr(vs,m,6);}
static void setup(const char*sf){fb=calloc(1,3840*2160*4);if(sf&&strcmp(sf,"-"))mapshm(sf);s64 e;off=clock_offset(uds,&e);const char*c=getenv("CODEC");if(c){const AVCodec*k=!strcmp(c,"av1")?avcodec_find_decoder_by_name("libdav1d"):avcodec_find_decoder(AV_CODEC_ID_H264);dc=avcodec_alloc_context3(k);dc->flags|=AV_CODEC_FLAG_LOW_DELAY;dc->thread_count=1;if(avcodec_open2(dc,k,0))die("dec");df=av_frame_alloc();dp=av_packet_alloc();}}
static void view(double secs,int vnc){int s=0;if(vnc){vopen();vreq(0);}else s=vm_dial(uds,P_SCREEN);struct samples l={0};u64 last=0;s64 end=0,st=now_ns();int warm=0;
  for(;;){int k=vnc?vget():get(s);if(k<0){printf("stream ended\n");break;}if(vnc)vreq(1);s64 t=now_ns();if(k){u64 v=strip();if(v!=last){last=v;double d=(double)(t+off-(s64)v);if(warm++>10&&d>0&&d<5e9)add(&l,d);if(warm==11){st=t;rxb=rxf=0;end=t+secs*1e9;dcap.n=dsend.n=0;}}}if(end&&t>end)break;if(now_ns()-st>(secs+20)*1e9)break;}
  double el=(now_ns()-st)/1e9;char nm[96];snprintf(nm,sizeof nm,"view %s %.1ffps %.1fMB/s",vnc?"vnc":"driver",rxf/el,rxb/el/1e6);report(nm,&l);if(!vnc){report("  from capture",&dcap);report("  from send",&dsend);}}
static void loop(double secs,int vnc){int s=0;if(vnc){vopen();vreq(0);}else s=vm_dial(uds,P_SCREEN);int in=vnc?0:vm_dial(uds,P_INPUT);struct samples l={0};u64 last=0;int k;do{k=vnc?vget():get(s);if(vnc)vreq(1);}while(k==0);if(k>0)last=strip();s64 end=now_ns()+secs*1e9;int miss=0;
  while(now_ns()<end){slp(5+rs()%4000/200.0);int x=200+rs()%100,y=300+rs()%100;s64 t=now_ns();if(vnc){vptr(x,y,0);vptr(x,y,1);}else{struct inev e={.type=I_BTN,.t_send=t,.x=x,.y=y,.state=1};wr(in,&e,sizeof e);}
    for(;;){struct pollfd p={vnc?vs:s,POLLIN};if(poll(&p,1,1000)<=0){miss++;break;}k=vnc?vget():get(s);if(k<0){printf("stream ended\n");goto out;}if(vnc)vreq(1);if(k){u64 v=strip();if(v!=last){last=v;add(&l,now_ns()-t);break;}}}
    if(vnc)vptr(x,y,0);else{struct inev e={.type=I_BTN,.x=x,.y=y,.state=0};wr(in,&e,sizeof e);}}
out:;char nm[64];snprintf(nm,sizeof nm,"loop %s miss=%d",vnc?"vnc":"driver",miss);report(nm,&l);}
static void input(double secs,int rate,int vnc){if(vnc)vopen();int in=vnc?0:vm_dial(uds,P_INPUT),lg=vm_dial(uds,P_APPLOG);usleep(100000);struct samples l={0};int lost=0,n=secs*rate;for(int i=0;i<n;i++){int x=100+(i%500),y=150+((i/500)%300);s64 t=now_ns();if(vnc)vptr(x,y,0);else{struct inev e={.type=I_MOVE,.t_send=t,.x=x,.y=y};wr(in,&e,sizeof e);}
    for(;;){struct pollfd p={lg,POLLIN};if(poll(&p,1,200)<=0){lost++;break;}struct applog a;if(rd(lg,&a,sizeof a)){printf("log ended\n");return;}if(a.type==I_MOVE&&fabsf(a.x-x)<1.5&&fabsf(a.y-y)<1.5){add(&l,a.t_recv-off-t);break;}}s64 w=t+1000000000LL/rate-now_ns();w+=(rs()%2000)*1000;if(w>0)slp(w/1e6);}
  char nm[64];snprintf(nm,sizeof nm,"input %s lost=%d",vnc?"vnc":"driver",lost);report(nm,&l);}
// An AI moves at 200 Hz; a person starts for 0.5 s every 1.5 s. The AI keeps to x<900, the person to x>1000.
static void*ai(void*p){int in=*(int*)p;for(u32 i=0;;i++){struct inev e={.type=I_MOVE,.x=100+i%700,.y=300,.actor=0};if(wr(in,&e,sizeof e))return 0;slp(5);}}
static void actors(int rounds){int a=vm_dial(uds,P_INPUT),h=vm_dial(uds,P_INPUT),lg=vm_dial(uds,P_APPLOG);pthread_t t;pthread_create(&t,0,ai,&a);struct samples l={0},back={0};int leak=0,seen=0;struct applog e;
  for(int r=0;r<rounds;r++){slp(1000);struct pollfd p={lg,POLLIN};while(poll(&p,1,0)>0)rd(lg,&e,sizeof e);s64 t0=now_ns(),lastp=0;int got=0;for(int i=0;i<60;i++){struct inev v={.type=I_MOVE,.x=1000+i,.y=400,.actor=1};lastp=now_ns();wr(h,&v,sizeof v);s64 u=now_ns()+8000000;while(now_ns()<u){if(poll(&p,1,1)<=0)continue;rd(lg,&e,sizeof e);if(e.x>950){if(!got){got=1;add(&l,e.t_recv-off-t0);}seen++;}else if(got)leak++;}}
    for(;;){if(poll(&p,1,3000)<=0)break;rd(lg,&e,sizeof e);if(e.x<950){add(&back,e.t_recv-off-lastp);break;}}}
  printf("actors person_events=%d ai_events_while_person_active=%d\n",seen,leak);report("  person takes over",&l);report("  AI returns after last person event",&back);}
// Starts a restoring VMM (the arguments) and times its first frames. API_SOCK and API_BODY make it load a
// Firecracker snapshot. "first frame" is a whole screen from the driver, "live" the first with a new time in it.
#include <sys/wait.h>
static void first(int c,char**v){s64 t0=now_ns();if(!fork()){int n=open(getenv("VMM_LOG")?:"/dev/null",O_WRONLY|O_CREAT|O_TRUNC,0600);dup2(n,1);dup2(n,2);execvp(v[0],v);_exit(127);}
  const char*as=getenv("API_SOCK");s64 tl=0;if(as){int s=-1;while(s<0){s=socket(AF_UNIX,SOCK_STREAM,0);struct sockaddr_un a={.sun_family=AF_UNIX};snprintf(a.sun_path,sizeof a.sun_path,"%s",as);if(connect(s,(void*)&a,sizeof a)){close(s);s=-1;usleep(500);}if(now_ns()-t0>10e9){printf("no api\n");exit(1);}}
    const char*b=getenv("API_BODY");char q[4096],r[4096]={0};int n=snprintf(q,sizeof q,"PUT /snapshot/load HTTP/1.1\r\nHost: x\r\nContent-Type: application/json\r\nContent-Length: %zu\r\n\r\n%s",strlen(b),b);wr(s,q,n);read(s,r,4095);tl=now_ns();if(!strstr(r," 204")){printf("load refused: %s\n",r);exit(1);}}
  int s;do{s=vm_try(uds,P_EXEC);if(s<0)usleep(500);if(now_ns()-t0>30e9){printf("no guest\n");exit(1);}}while(s<0);close(s);s64 tg=now_ns(),tf=0,tv=0;u64 v0=0;rxb=0;
  do{s=vm_try(uds,P_SCREEN);if(s<0)usleep(500);}while(s<0&&now_ns()-t0<30e9);
  while(now_ns()-t0<15e9){struct pollfd p={s,POLLIN};if(poll(&p,1,5000)<=0){printf("no frame for 5 s; ");break;}int k=get(s);if(k<0){close(s);usleep(500);s=vm_try(uds,P_SCREEN);if(s<0)break;continue;}if(!k)continue;u64 w=strip();if(!tf){tf=now_ns();v0=w;}else if(w!=v0){tv=now_ns();break;}}
  printf("restore: loaded=%.0f guest answers=%.0f first frame=%.0f live frame=%.0f ms\n",tl?(tl-t0)/1e6:NAN,(tg-t0)/1e6,tf?(tf-t0)/1e6:NAN,tv?(tv-t0)/1e6:NAN);}
int main(int c,char**v){if(c<3){fprintf(stderr,"usage: host <uds> <cmd> ...\n");return 2;}uds=v[1];const char*m=v[2];signal(SIGPIPE,SIG_IGN);srand(getpid());setvbuf(stdout,0,_IOLBF,0);
  if(!strcmp(m,"exec"))return do_exec(v[3]);if(!strcmp(m,"wait")){s64 t=now_ns();int s;while((s=vm_try(uds,P_EXEC))<0){if(now_ns()-t>60000000000LL){printf("no guest\n");return 1;}usleep(2000);}printf("guest up after %.0f ms\n",(now_ns()-t)/1e6);return 0;}
  if(!strcmp(m,"sync")){s64 e;off=clock_offset(uds,&e);printf("offset=%ld err=%.3fms\n",off,e/1e6);return 0;}
  if(!strcmp(m,"first")){fb=calloc(1,3840*2160*4);if(strcmp(v[3],"-"))mapshm(v[3]);first(c-4,v+4);return 0;}if(!strcmp(m,"xfer")){xfer(c-3,v+3);return 0;}setup(c>4?v[4]:0);double s=c>3?atof(v[3]):20;
  if(!strcmp(m,"view"))view(s,0);else if(!strcmp(m,"vncview"))view(s,1);else if(!strcmp(m,"loop"))loop(s,0);else if(!strcmp(m,"vncloop"))loop(s,1);else if(!strcmp(m,"input"))input(s,100,0);else if(!strcmp(m,"vncinput"))input(s,100,1);else if(!strcmp(m,"actors"))actors(s);else return 2;return 0;}
