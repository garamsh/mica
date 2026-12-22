// The X11 screen driver under test: XDamage and MIT-SHM, sends each damaged rectangle, or the whole
// screen encoded, to the host on vsock. Pushes on damage, no polling. With SHM_DEV it writes pixels
// into the memory shared with the host and sends only the header.
#include "common.h"
#include "enc.h"
#include <X11/Xlib.h>
#include <X11/Xutil.h>
#include <X11/extensions/XShm.h>
#include <X11/extensions/Xdamage.h>
#include <X11/extensions/Xfixes.h>
#include <sys/shm.h>
u8*shm_map(size_t*len);
int main(int argc,char**argv){const char*codec=0;int full=0;for(int i=1;i<argc;i++){if(!strcmp(argv[i],"-codec"))codec=argv[++i];if(!strcmp(argv[i],"-full"))full=1;}
  signal(SIGPIPE,SIG_IGN);Display*d=XOpenDisplay(0);if(!d)die("display");int sc=DefaultScreen(d),W=DisplayWidth(d,sc),H=DisplayHeight(d,sc);Window r=RootWindow(d,sc);
  XShmSegmentInfo si;XImage*im=XShmCreateImage(d,DefaultVisual(d,sc),24,ZPixmap,0,&si,W,H);si.shmid=shmget(IPC_PRIVATE,(size_t)im->bytes_per_line*H,IPC_CREAT|0600);si.shmaddr=im->data=shmat(si.shmid,0,0);si.readOnly=0;XShmAttach(d,&si);
  int ev,er;if(!XDamageQueryExtension(d,&ev,&er))die("damage");Damage dm=XDamageCreate(d,r,XDamageReportNonEmpty);
  size_t sl=0;u8*shm=getenv("SHM_DEV")?shm_map(&sl):0;u32 slot=0;int ls=vs_listen(P_SCREEN);
  for(;;){int c=accept(ls,0,0);if(c<0)continue;struct enc*e=codec?enc_new(codec,W,H):0;u64 seq=0;int first=1;
    for(;;){if(!first){XEvent x;struct pollfd p[2]={{ConnectionNumber(d),POLLIN},{c,POLLHUP}};if(!XPending(d)){poll(p,2,-1);if(p[1].revents)break;}if(!XPending(d))continue;XNextEvent(d,&x);if(x.type!=ev+XDamageNotify)continue;}
      XRectangle b={0,0,W,H};XserverRegion rg=XFixesCreateRegion(d,0,0);XDamageSubtract(d,dm,None,rg);int n;XRectangle bb,*rs=XFixesFetchRegionAndBounds(d,rg,&n,&bb);XFixesDestroyRegion(d,rg);if(rs)XFree(rs);
      if(!first&&!codec&&!full)b=bb;if(!b.width||!b.height)continue;first=0;
      struct frame f={.magic=F_MAGIC,.x=b.x,.y=b.y,.w=b.width,.h=b.height,.seq=seq++};
      im->width=b.width;im->height=b.height;im->bytes_per_line=b.width*4;XShmGetImage(d,r,im,b.x,b.y,AllPlanes);f.t_cap=now_ns();f.len=(u32)b.width*b.height*4;const void*data=im->data;
      if(e){int k=enc_run(e,(u8*)im->data,W*4);if(k<=0)continue;f.kind=K_VIDEO;f.len=k;data=e->p->data;}
      else if(shm){f.kind=K_SHM;f.slot=slot++%4;memcpy(shm+(size_t)f.slot*(sl/4),data,f.len);__sync_synchronize();data=0;}
      f.t_send=now_ns();if(wr(c,&f,sizeof f)||(data&&wr(c,data,f.len)))break;}
    close(c);}}
