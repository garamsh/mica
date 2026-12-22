// Sound under test through PipeWire. tone: an app that plays a time-coded mark every 250 ms.
// cap: the speaker driver, records a sink's monitor and pushes it to the host. mic: the microphone
// driver, a source the host feeds. rec: an app that records and logs each mark's age.
#include "common.h"
#include <pipewire/pipewire.h>
#include <spa/param/audio/format-utils.h>
#define RATE 48000
static struct pw_main_loop*ml;static struct pw_stream*st;static int role,lat=128,lc=-1,ls;static s64 last;
// A mark is one sample of 0.5 then 64 samples of +-0.25, a 64-bit time.
static float pend[65];static int pn=65;
#define RB (1<<14)
static float ring[RB];static volatile u32 rw_,rr_;
static struct samples L;static int st8=-1;static u64 acc;
static void mark(s64 t){pend[0]=0.5;for(int b=0;b<64;b++)pend[b+1]=(t>>b)&1?0.25:-0.25;pn=0;}
static void proc(void*u){struct pw_buffer*b=pw_stream_dequeue_buffer(st);if(!b)return;struct spa_data*d=&b->buffer->datas[0];float*p=d->data;if(!p){pw_stream_queue_buffer(st,b);return;}
  if(role==0||role==2){u32 n=d->maxsize/4;if(b->requested&&b->requested<n)n=b->requested;s64 t=now_ns();if(role==0&&t-last>250000000){last=t;mark(t);}
    for(u32 i=0;i<n;i++){if(role==0)p[i]=pn<65?pend[pn++]:0;else p[i]=rr_!=rw_?ring[rr_++%RB]:0;}
    if(role==2){u32 fill=rw_-rr_;if(fill>(u32)lat*4)rr_+=fill-lat*2;}
    d->chunk->offset=0;d->chunk->stride=4;d->chunk->size=n*4;}
  else{u32 n=d->chunk->size/4;p+=d->chunk->offset/4;s64 t=now_ns();if(role==1){if(lc>=0){struct frame f={.magic=F_MAGIC,.len=n*4,.t_cap=t};if(wr(lc,&f,sizeof f)||wr(lc,p,n*4)){close(lc);lc=-1;}}}
    else for(u32 i=0;i<n;i++){if(st8<0){if(p[i]>0.45)st8=0,acc=0;}else{if(p[i]>0)acc|=1ULL<<st8;if(++st8==64){st8=-1;double v=t-(s64)acc;if(v>0&&v<2e9)add(&L,v);}}}}
  pw_stream_queue_buffer(st,b);}
static const struct pw_stream_events ev={PW_VERSION_STREAM_EVENTS,.process=proc};
static void*net(void*x){for(;;){int c=accept(ls,0,0);if(c<0)continue;if(role==1){lc=c;continue;}float b[256];while(!rd(c,b,sizeof(float)*lat))for(int i=0;i<lat;i++)ring[rw_++%RB]=b[i];close(c);}}
static void done(void*u,int s){report("audio app-recorded",&L);exit(0);}
int main(int c,char**v){role=!strcmp(v[1],"tone")?0:!strcmp(v[1],"cap")?1:!strcmp(v[1],"mic")?2:3;if(c>2)lat=atoi(v[2]);signal(SIGPIPE,SIG_IGN);pw_init(&c,&v);ml=pw_main_loop_new(0);char q[32];snprintf(q,32,"%d/%d",lat,RATE);
  struct pw_properties*p=pw_properties_new(PW_KEY_MEDIA_TYPE,"Audio",PW_KEY_NODE_LATENCY,q,PW_KEY_NODE_NAME,v[1],0);if(role==0)pw_properties_set(p,PW_KEY_MEDIA_CATEGORY,"Playback");if(role==1){pw_properties_set(p,PW_KEY_MEDIA_CATEGORY,"Capture");pw_properties_set(p,PW_KEY_STREAM_CAPTURE_SINK,"true");}if(role==2)pw_properties_set(p,PW_KEY_MEDIA_CLASS,"Audio/Source");if(role==3)pw_properties_set(p,PW_KEY_MEDIA_CATEGORY,"Capture");
  st=pw_stream_new_simple(pw_main_loop_get_loop(ml),v[1],p,&ev,0);u8 buf[1024];struct spa_pod_builder b=SPA_POD_BUILDER_INIT(buf,sizeof buf);struct spa_audio_info_raw a={.format=SPA_AUDIO_FORMAT_F32,.channels=1,.rate=RATE,.position={SPA_AUDIO_CHANNEL_MONO}};const struct spa_pod*pr[1]={spa_format_audio_raw_build(&b,SPA_PARAM_EnumFormat,&a)};
  if(role==1||role==2){ls=vs_listen(role==1?P_AUDIO:P_AUDIO+1);pthread_t t;pthread_create(&t,0,net,0);}
  if(pw_stream_connect(st,role==1||role==3?PW_DIRECTION_INPUT:PW_DIRECTION_OUTPUT,PW_ID_ANY,(role==2?0:PW_STREAM_FLAG_AUTOCONNECT)|PW_STREAM_FLAG_MAP_BUFFERS|PW_STREAM_FLAG_RT_PROCESS,pr,1)<0)die("connect");
  if(role==3){pw_loop_add_signal(pw_main_loop_get_loop(ml),SIGTERM,done,0);pw_loop_add_signal(pw_main_loop_get_loop(ml),SIGINT,done,0);}pw_main_loop_run(ml);}
