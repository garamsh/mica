// The input driver under test. One vsock connection per actor; injects by XTest, uinput or the
// wlroots virtual pointer. With -arb a person's event silences the AI's for ARB_MS.
#include "common.h"
#include <linux/uinput.h>
#include <sys/ioctl.h>
#include <X11/Xlib.h>
#include <X11/extensions/XTest.h>
#include <wayland-client.h>
#include "wlr-virtual-pointer-unstable-v1.h"
static int mode,W=1920,H=1080,arb,ufd[2];static Display*xd;static struct wl_display*wd;static struct zwlr_virtual_pointer_manager_v1*vm;static struct zwlr_virtual_pointer_v1*vp[2];static pthread_mutex_t mu=PTHREAD_MUTEX_INITIALIZER;static s64 human;static u32 dropped;
static void g_add(void*d,struct wl_registry*r,u32 id,const char*i,u32 v){if(!strcmp(i,zwlr_virtual_pointer_manager_v1_interface.name))vm=wl_registry_bind(r,id,&zwlr_virtual_pointer_manager_v1_interface,1);}
static void g_rm(void*d,struct wl_registry*r,u32 i){}static const struct wl_registry_listener rl={g_add,g_rm};
static void em(int f,int t,int c,int v){struct input_event e={.type=t,.code=c,.value=v};if(write(f,&e,sizeof e)<0)perror("uinput");}
static int mkui(const char*nm){int f=open("/dev/uinput",O_WRONLY|O_NONBLOCK);if(f<0)die("uinput");ioctl(f,UI_SET_EVBIT,EV_KEY);ioctl(f,UI_SET_KEYBIT,BTN_LEFT);ioctl(f,UI_SET_KEYBIT,BTN_RIGHT);ioctl(f,UI_SET_KEYBIT,BTN_MIDDLE);for(int k=1;k<120;k++)ioctl(f,UI_SET_KEYBIT,k);ioctl(f,UI_SET_EVBIT,EV_ABS);ioctl(f,UI_SET_PROPBIT,INPUT_PROP_POINTER);
  struct uinput_abs_setup a={.code=ABS_X,.absinfo={.maximum=W-1}};ioctl(f,UI_ABS_SETUP,&a);a.code=ABS_Y;a.absinfo.maximum=H-1;ioctl(f,UI_ABS_SETUP,&a);struct uinput_setup s={.id={.bustype=BUS_VIRTUAL,.vendor=1,.product=2}};snprintf(s.name,sizeof s.name,"%s",nm);ioctl(f,UI_DEV_SETUP,&s);if(ioctl(f,UI_DEV_CREATE))die("create");return f;}
static void put(struct inev*e){int a=e->actor&1;pthread_mutex_lock(&mu);s64 t=now_ns();
  if(arb){if(a==1)human=t;else if(human&&t-human<arb*1000000LL){dropped++;pthread_mutex_unlock(&mu);return;}}
  if(mode==0){if(e->type==I_KEY)XTestFakeKeyEvent(xd,e->code+8,e->state,0);else{XTestFakeMotionEvent(xd,0,e->x,e->y,0);if(e->type==I_BTN)XTestFakeButtonEvent(xd,1,e->state,0);}XFlush(xd);}
  else if(mode==1){int f=ufd[a];if(e->type==I_KEY)em(f,EV_KEY,e->code,e->state);else{em(f,EV_ABS,ABS_X,e->x);em(f,EV_ABS,ABS_Y,e->y);if(e->type==I_BTN)em(f,EV_KEY,BTN_LEFT,e->state);}em(f,EV_SYN,SYN_REPORT,0);}
  else{zwlr_virtual_pointer_v1_motion_absolute(vp[a],t/1000000,e->x,e->y,W,H);if(e->type==I_BTN)zwlr_virtual_pointer_v1_button(vp[a],t/1000000,BTN_LEFT,e->state);zwlr_virtual_pointer_v1_frame(vp[a]);wl_display_flush(wd);}
  pthread_mutex_unlock(&mu);}
static void*conn(void*p){int c=(int)(long)p;struct inev e;while(!rd(c,&e,sizeof e)){if(e.type==99){u32 v=dropped;wr(c,&v,4);dropped=0;human=0;continue;}put(&e);}close(c);return 0;}
int main(int argc,char**argv){for(int i=1;i<argc;i++){if(!strcmp(argv[i],"xtest"))mode=0;if(!strcmp(argv[i],"uinput"))mode=1;if(!strcmp(argv[i],"wlr"))mode=2;if(!strcmp(argv[i],"-arb"))arb=atoi(argv[++i]);}
  signal(SIGPIPE,SIG_IGN);if(mode==0){xd=XOpenDisplay(0);if(!xd)die("x");}else if(mode==1){ufd[0]=mkui("spike-ai");ufd[1]=mkui("spike-person");}else{wd=wl_display_connect(0);if(!wd)die("wl");struct wl_registry*r=wl_display_get_registry(wd);wl_registry_add_listener(r,&rl,0);wl_display_roundtrip(wd);if(!vm)die("no virtual pointer");for(int i=0;i<2;i++)vp[i]=zwlr_virtual_pointer_manager_v1_create_virtual_pointer(vm,0);wl_display_roundtrip(wd);}
  int s=vs_listen(P_INPUT);for(;;){int c=accept(s,0,0);if(c<0)continue;pthread_t t;pthread_create(&t,0,conn,(void*)(long)c);pthread_detach(t);}}
