// The Wayland app under test, fullscreen: same behaviour as xapp.c.
#include "common.h"
#include <linux/input-event-codes.h>
#include <wayland-client.h>
#include "xdg-shell.h"
static struct wl_compositor*comp;static struct wl_shm*shm;static struct xdg_wm_base*wm;static struct wl_seat*seat[8];static int nseat;
static int W=800,H=600,period=0,SW=0,SH=0,draw,n,lc=-1,conf;static float cx,cy;static struct wl_surface*sf;
struct buf{struct wl_buffer*b;u32*px;int busy;};static struct buf bf[3];
static void lg(u32 t,float x,float y){struct applog l={.type=t,.t_recv=now_ns(),.x=x,.y=y};if(lc>=0&&wr(lc,&l,sizeof l)){close(lc);lc=-1;}}
static void p_en(void*d,struct wl_pointer*p,u32 s,struct wl_surface*f,wl_fixed_t x,wl_fixed_t y){cx=wl_fixed_to_double(x);cy=wl_fixed_to_double(y);}
static void p_lv(void*d,struct wl_pointer*p,u32 s,struct wl_surface*f){}
static void p_mo(void*d,struct wl_pointer*p,u32 t,wl_fixed_t x,wl_fixed_t y){cx=wl_fixed_to_double(x);cy=wl_fixed_to_double(y);lg(I_MOVE,cx,cy);}
static void p_bt(void*d,struct wl_pointer*p,u32 s,u32 t,u32 b,u32 st){if(st){lg(I_BTN,cx,cy);draw=!period;}}
static void p_ax(void*d,struct wl_pointer*p,u32 t,u32 a,wl_fixed_t v){}static void p_fr(void*d,struct wl_pointer*p){}static void p_as(void*d,struct wl_pointer*p,u32 a){}static void p_at(void*d,struct wl_pointer*p,u32 t,u32 a){}static void p_ad(void*d,struct wl_pointer*p,u32 a,int32_t v){}
static const struct wl_pointer_listener pl={p_en,p_lv,p_mo,p_bt,p_ax,p_fr,p_as,p_at,p_ad};
static void k_km(void*d,struct wl_keyboard*k,u32 f,int fd,u32 s){close(fd);}static void k_en(void*d,struct wl_keyboard*k,u32 s,struct wl_surface*f,struct wl_array*a){}static void k_lv(void*d,struct wl_keyboard*k,u32 s,struct wl_surface*f){}
static void k_ky(void*d,struct wl_keyboard*k,u32 s,u32 t,u32 c,u32 st){if(st)lg(I_KEY,c,0);}static void k_md(void*d,struct wl_keyboard*k,u32 s,u32 a,u32 b,u32 c,u32 g){}static void k_rp(void*d,struct wl_keyboard*k,int r,int dl){}
static const struct wl_keyboard_listener kl={k_km,k_en,k_lv,k_ky,k_md,k_rp};
static void s_cap(void*d,struct wl_seat*s,u32 c){static void*have[8][2];int i=(long)d;if((c&1)&&!have[i][0])wl_pointer_add_listener(have[i][0]=wl_seat_get_pointer(s),&pl,0);if((c&2)&&!have[i][1])wl_keyboard_add_listener(have[i][1]=wl_seat_get_keyboard(s),&kl,0);}
static void s_nm(void*d,struct wl_seat*s,const char*nm){}static const struct wl_seat_listener sl={s_cap,s_nm};
static void ping(void*d,struct xdg_wm_base*w,u32 s){xdg_wm_base_pong(w,s);}static const struct xdg_wm_base_listener wl={ping};
static void g_add(void*d,struct wl_registry*r,u32 id,const char*i,u32 v){if(!strcmp(i,"wl_compositor"))comp=wl_registry_bind(r,id,&wl_compositor_interface,4);else if(!strcmp(i,"wl_shm"))shm=wl_registry_bind(r,id,&wl_shm_interface,1);
  else if(!strcmp(i,"xdg_wm_base")){wm=wl_registry_bind(r,id,&xdg_wm_base_interface,1);xdg_wm_base_add_listener(wm,&wl,0);}else if(!strcmp(i,"wl_seat")&&nseat<8){seat[nseat]=wl_registry_bind(r,id,&wl_seat_interface,5);wl_seat_add_listener(seat[nseat],&sl,(void*)(long)nseat);nseat++;}}
static void g_rm(void*d,struct wl_registry*r,u32 i){}static const struct wl_registry_listener rl={g_add,g_rm};
static void rel(void*d,struct wl_buffer*b){((struct buf*)d)->busy=0;}static const struct wl_buffer_listener bl={rel};
static void xs_c(void*d,struct xdg_surface*x,u32 s){xdg_surface_ack_configure(x,s);conf=1;}static const struct xdg_surface_listener xsl={xs_c};
static void t_c(void*d,struct xdg_toplevel*t,int w,int h,struct wl_array*a){if(w&&h&&!SW){SW=w;SH=h;}}static void t_x(void*d,struct xdg_toplevel*t){exit(0);}static const struct xdg_toplevel_listener tl={t_c,t_x};
int main(int argc,char**argv){for(int i=1;i<argc;i++){if(!strcmp(argv[i],"-size"))sscanf(argv[++i],"%dx%d",&W,&H);else if(!strcmp(argv[i],"-period"))period=atoi(argv[++i]);}
  signal(SIGPIPE,SIG_IGN);struct wl_display*d=wl_display_connect(0);if(!d)die("wayland");struct wl_registry*r=wl_display_get_registry(d);wl_registry_add_listener(r,&rl,0);wl_display_roundtrip(d);
  sf=wl_compositor_create_surface(comp);struct xdg_surface*xs=xdg_wm_base_get_xdg_surface(wm,sf);xdg_surface_add_listener(xs,&xsl,0);struct xdg_toplevel*t=xdg_surface_get_toplevel(xs);xdg_toplevel_add_listener(t,&tl,0);xdg_toplevel_set_app_id(t,"spike");xdg_toplevel_set_fullscreen(t,0);wl_surface_commit(sf);
  while(!conf)wl_display_dispatch(d);if(!SW){SW=1920;SH=1080;}if(W>SW-SX)W=SW-SX;if(H>SH-SY)H=SH-SY;
  size_t sz=(size_t)SW*SH*4;for(int i=0;i<3;i++){int f=memfd_create("b",0);if(ftruncate(f,sz))die("trunc");bf[i].px=mmap(0,sz,3,MAP_SHARED,f,0);memset(bf[i].px,0x80,sz);struct wl_shm_pool*p=wl_shm_create_pool(shm,f,sz);bf[i].b=wl_shm_pool_create_buffer(p,0,SW,SH,SW*4,WL_SHM_FORMAT_XRGB8888);wl_buffer_add_listener(bf[i].b,&bl,&bf[i]);}
  draw=1;int ls=vs_listen(P_APPLOG);s64 next=now_ns()+period*1000000LL;
  for(;;){while(wl_display_prepare_read(d))wl_display_dispatch_pending(d);wl_display_flush(d);
    struct pollfd p[2]={{wl_display_get_fd(d),POLLIN},{ls,POLLIN}};struct timespec ts={3600,0};if(draw)ts.tv_sec=0,ts.tv_nsec=200000;else if(period){s64 q=next-now_ns();if(q<0)q=0;ts.tv_sec=q/1000000000;ts.tv_nsec=q%1000000000;}
    ppoll(p,2,&ts,0);if(p[0].revents)wl_display_read_events(d);else wl_display_cancel_read(d);wl_display_dispatch_pending(d);
    if(p[1].revents){int c=accept(ls,0,0);if(c>=0){if(lc>=0)close(lc);lc=c;}}
    if(period&&now_ns()>=next){draw=1;next+=period*1000000LL;if(next<now_ns())next=now_ns()+period*1000000LL;}
    if(draw){struct buf*b=0;for(int i=0;i<3;i++)if(!bf[i].busy){b=&bf[i];break;}if(!b)continue;draw=0;n++;u32*px=b->px+SY*SW+SX;
      for(int y=0;y<H;y++)for(int x=0;x<W;x++)px[y*SW+x]=0xff000000|(((y*W+x)*7+n*4099)&0xffffff&~((y/9)&1?0:0xf0f0f0));s64 t=now_ns();strip_draw(px,SW,t);b->busy=1;
      wl_surface_attach(sf,b->b,0,0);if(n<4)wl_surface_damage_buffer(sf,0,0,SW,SH);else wl_surface_damage_buffer(sf,SX,SY,W,H);wl_surface_commit(sf);wl_display_flush(d);}}}
