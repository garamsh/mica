// The Wayland screen driver under test: ext-image-copy-capture-v1 on the first output, one session,
// each frame waits in the compositor until there is damage. Sends as xcap.c does.
#include "common.h"
#include "enc.h"
#include <wayland-client.h>
#include "ext-image-copy-capture-v1.h"
#include "ext-image-capture-source-v1.h"
u8*shm_map(size_t*len);
static struct wl_shm*shm;static struct wl_output*out;static struct ext_output_image_capture_source_manager_v1*sm;static struct ext_image_copy_capture_manager_v1*cm;
static u32 W,H,fmt;static int cons,ready,failed;static int dx0,dy0,dx1,dy1;
static void g_add(void*d,struct wl_registry*r,u32 id,const char*i,u32 v){if(!strcmp(i,"wl_shm"))shm=wl_registry_bind(r,id,&wl_shm_interface,1);else if(!strcmp(i,"wl_output")&&!out)out=wl_registry_bind(r,id,&wl_output_interface,1);
  else if(!strcmp(i,ext_output_image_capture_source_manager_v1_interface.name))sm=wl_registry_bind(r,id,&ext_output_image_capture_source_manager_v1_interface,1);else if(!strcmp(i,ext_image_copy_capture_manager_v1_interface.name))cm=wl_registry_bind(r,id,&ext_image_copy_capture_manager_v1_interface,1);}
static void g_rm(void*d,struct wl_registry*r,u32 i){}static const struct wl_registry_listener rl={g_add,g_rm};
static void c_sz(void*d,struct ext_image_copy_capture_session_v1*s,u32 w,u32 h){W=w;H=h;}static void c_sf(void*d,struct ext_image_copy_capture_session_v1*s,u32 f){if(f==WL_SHM_FORMAT_XRGB8888||f==WL_SHM_FORMAT_ARGB8888)fmt=f;}
static void c_dd(void*d,struct ext_image_copy_capture_session_v1*s,struct wl_array*a){}static void c_df(void*d,struct ext_image_copy_capture_session_v1*s,u32 f,struct wl_array*a){}static void c_dn(void*d,struct ext_image_copy_capture_session_v1*s){cons=1;}static void c_st(void*d,struct ext_image_copy_capture_session_v1*s){fprintf(stderr,"session stopped\n");exit(1);}
static const struct ext_image_copy_capture_session_v1_listener sl={c_sz,c_sf,c_dd,c_df,c_dn,c_st};
static void f_tr(void*d,struct ext_image_copy_capture_frame_v1*f,u32 t){}static void f_dm(void*d,struct ext_image_copy_capture_frame_v1*f,int x,int y,int w,int h){if(x<dx0)dx0=x;if(y<dy0)dy0=y;if(x+w>dx1)dx1=x+w;if(y+h>dy1)dy1=y+h;}
static void f_pt(void*d,struct ext_image_copy_capture_frame_v1*f,u32 a,u32 b,u32 c){}static void f_rd(void*d,struct ext_image_copy_capture_frame_v1*f){ready=1;}static void f_fl(void*d,struct ext_image_copy_capture_frame_v1*f,u32 r){fprintf(stderr,"frame failed %u\n",r);failed=1;}
static const struct ext_image_copy_capture_frame_v1_listener fl={f_tr,f_dm,f_pt,f_rd,f_fl};
int main(int argc,char**argv){const char*codec=0;int full=0;for(int i=1;i<argc;i++){if(!strcmp(argv[i],"-codec"))codec=argv[++i];if(!strcmp(argv[i],"-full"))full=1;}
  signal(SIGPIPE,SIG_IGN);struct wl_display*d=wl_display_connect(0);if(!d)die("wayland");struct wl_registry*r=wl_display_get_registry(d);wl_registry_add_listener(r,&rl,0);wl_display_roundtrip(d);if(!sm||!cm||!out){fprintf(stderr,"no ext-image-copy-capture\n");return 1;}
  size_t sl_=0;u8*sh=getenv("SHM_DEV")?shm_map(&sl_):0;u32 slot=0;int ls=vs_listen(P_SCREEN);
  for(;;){int c=accept(ls,0,0);if(c<0)continue;cons=0;struct ext_image_capture_source_v1*src=ext_output_image_capture_source_manager_v1_create_source(sm,out);struct ext_image_copy_capture_session_v1*s=ext_image_copy_capture_manager_v1_create_session(cm,src,1);ext_image_copy_capture_session_v1_add_listener(s,&sl,0);
    while(!cons)if(wl_display_dispatch(d)<0)die("dispatch");size_t sz=(size_t)W*H*4;int mf=memfd_create("c",0);if(ftruncate(mf,sz))die("t");u8*px=mmap(0,sz,3,MAP_SHARED,mf,0);struct wl_shm_pool*p=wl_shm_create_pool(shm,mf,sz);struct wl_buffer*b=wl_shm_pool_create_buffer(p,0,W,H,W*4,fmt);
    struct enc*e=codec?enc_new(codec,W,H):0;u64 seq=0;u8*pk=malloc(sz);int bad=0;
    while(!bad){struct ext_image_copy_capture_frame_v1*f=ext_image_copy_capture_session_v1_create_frame(s);ext_image_copy_capture_frame_v1_add_listener(f,&fl,0);ext_image_copy_capture_frame_v1_attach_buffer(f,b);if(!seq)ext_image_copy_capture_frame_v1_damage_buffer(f,0,0,W,H);dx0=dy0=1<<30;dx1=dy1=0;ready=failed=0;ext_image_copy_capture_frame_v1_capture(f);
      while(!ready&&!failed){while(wl_display_prepare_read(d))wl_display_dispatch_pending(d);wl_display_flush(d);struct pollfd q[2]={{wl_display_get_fd(d),POLLIN},{c,POLLHUP}};if(ready||failed){wl_display_cancel_read(d);break;}poll(q,2,-1);if(q[1].revents){wl_display_cancel_read(d);bad=1;break;}wl_display_read_events(d);wl_display_dispatch_pending(d);}
      s64 tc=now_ns();ext_image_copy_capture_frame_v1_destroy(f);if(bad)break;if(failed){usleep(1000);continue;}
      if(!seq||full||dx1<=dx0){dx0=dy0=0;dx1=W;dy1=H;}if(dx1>(int)W)dx1=W;if(dy1>(int)H)dy1=H;
      struct frame h={.magic=F_MAGIC,.x=dx0,.y=dy0,.w=dx1-dx0,.h=dy1-dy0,.seq=seq++,.t_cap=tc};h.len=h.w*h.h*4;const void*data=0;
      if(e){int k=enc_run(e,px,W*4);if(k<=0)continue;h.kind=K_VIDEO;h.x=h.y=0;h.w=W;h.h=H;h.len=k;data=e->p->data;}
      else{u8*to=sh?sh+(size_t)(slot%4)*(sl_/4):pk;for(u32 y=0;y<h.h;y++)memcpy(to+(size_t)y*h.w*4,px+((size_t)(h.y+y)*W+h.x)*4,h.w*4);if(sh){h.kind=K_SHM;h.slot=slot++%4;__sync_synchronize();}else data=pk;}
      h.t_send=now_ns();if(wr(c,&h,sizeof h)||(data&&wr(c,data,h.len)))bad=1;}
    ext_image_copy_capture_session_v1_destroy(s);ext_image_capture_source_v1_destroy(src);wl_buffer_destroy(b);wl_shm_pool_destroy(p);munmap(px,sz);close(mf);free(pk);close(c);wl_display_roundtrip(d);}}
