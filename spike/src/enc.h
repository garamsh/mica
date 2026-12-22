// Software video encoding with libavcodec, for both captures. FLAGS: h264 (x264) or av1 (SVT-AV1).
#pragma once
#include <libavcodec/avcodec.h>
#include <libavutil/opt.h>
#include <libswscale/swscale.h>
struct enc{AVCodecContext*c;AVFrame*f;AVPacket*p;struct SwsContext*s;s64 pts;};
static struct enc*enc_new(const char*name,int w,int h){struct enc*e=calloc(1,sizeof*e);const AVCodec*k=avcodec_find_encoder_by_name(!strcmp(name,"av1")?"libsvtav1":"libx264");if(!k)die("encoder");
  e->c=avcodec_alloc_context3(k);e->c->width=w;e->c->height=h;e->c->pix_fmt=AV_PIX_FMT_YUV420P;e->c->time_base=(AVRational){1,60};e->c->framerate=(AVRational){60,1};e->c->gop_size=600;e->c->max_b_frames=0;e->c->thread_count=atoi(getenv("ENC_THREADS")?:"2");
  if(!strcmp(name,"av1")){av_opt_set(e->c->priv_data,"preset","12",0);av_opt_set(e->c->priv_data,"crf","35",0);av_opt_set(e->c->priv_data,"svtav1-params","pred-struct=1:lookahead=0:lp=2:scm=1",0);}
  else{av_opt_set(e->c->priv_data,"preset","ultrafast",0);av_opt_set(e->c->priv_data,"tune","zerolatency",0);av_opt_set(e->c->priv_data,"crf","23",0);}
  if(avcodec_open2(e->c,k,0)<0)die("open encoder");e->f=av_frame_alloc();e->f->format=AV_PIX_FMT_YUV420P;e->f->width=w;e->f->height=h;av_frame_get_buffer(e->f,0);e->p=av_packet_alloc();
  e->s=sws_getContext(w,h,AV_PIX_FMT_BGR0,w,h,AV_PIX_FMT_YUV420P,SWS_POINT,0,0,0);return e;}
// Encodes one BGRX image; the packet stays in e->p. Returns its size, 0 when the encoder holds it back.
static int enc_run(struct enc*e,const u8*px,int stride){av_frame_make_writable(e->f);const u8*s[1]={px};int st[1]={stride};sws_scale(e->s,s,st,0,e->c->height,e->f->data,e->f->linesize);e->f->pts=e->pts++;av_packet_unref(e->p);
  if(avcodec_send_frame(e->c,e->f)<0)return -1;return avcodec_receive_packet(e->c,e->p)?0:e->p->size;}
