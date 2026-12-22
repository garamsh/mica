// The X11 app under test: draws the time into its window periodically or on a click, and logs input.
#include "common.h"
#include <X11/Xlib.h>
#include <X11/Xutil.h>
int main(int argc,char**argv){int W=800,H=600,period=0;for(int i=1;i<argc;i++){if(!strcmp(argv[i],"-size"))sscanf(argv[++i],"%dx%d",&W,&H);else if(!strcmp(argv[i],"-period"))period=atoi(argv[++i]);}
  Display*d=XOpenDisplay(0);if(!d)die("display");int sc=DefaultScreen(d);XSetWindowAttributes a={.override_redirect=1,.background_pixel=0x808080,.event_mask=ExposureMask|ButtonPressMask|ButtonReleaseMask|PointerMotionMask|KeyPressMask};
  Window w=XCreateWindow(d,RootWindow(d,sc),SX,SY,W,H,0,24,InputOutput,DefaultVisual(d,sc),CWOverrideRedirect|CWBackPixel|CWEventMask,&a);XMapRaised(d,w);
  XSync(d,0);XSetInputFocus(d,w,RevertToParent,CurrentTime);
  GC gc=XCreateGC(d,w,0,0);u32*px=malloc(W*H*4);XImage*im=XCreateImage(d,DefaultVisual(d,sc),24,ZPixmap,0,(char*)px,W,H,32,W*4);
  int ls=vs_listen(P_APPLOG),lc=-1;fcntl(ls,F_SETFL,O_NONBLOCK);u32 n=0;s64 next=now_ns();
  for(;;){int draw=0;struct pollfd p[2]={{ConnectionNumber(d),POLLIN},{ls,POLLIN}};
    while(XPending(d)){XEvent e;XNextEvent(d,&e);s64 t=now_ns();struct applog l={.t_recv=t};
      if(e.type==ButtonPress){draw=!period;l.type=I_BTN;l.x=e.xbutton.x_root;l.y=e.xbutton.y_root;}else if(e.type==MotionNotify){l.type=I_MOVE;l.x=e.xmotion.x_root;l.y=e.xmotion.y_root;}
      else if(e.type==KeyPress){l.type=I_KEY;l.x=e.xkey.keycode-8;}else{if(e.type==Expose&&!n)draw=1;continue;}
      if(lc>=0&&wr(lc,&l,sizeof l)){close(lc);lc=-1;}}
    if(period&&now_ns()>=next){draw=1;next+=period*1000000LL;if(next<now_ns())next=now_ns()+period*1000000LL;}
    if(draw){n++;for(int i=0;i<W*H;i++)px[i]=0xff000000|((i*7+n*4099)&0xffffff&~((i/W/9)&1?0:0xf0f0f0));s64 t=now_ns();strip_draw(px,W,t);XPutImage(d,w,gc,im,0,0,0,0,W,H);XFlush(d);}
    int to=period?(next-now_ns())/1000000:-1;if(period&&to<0)to=0;if(XPending(d))continue;
    if(period){struct timespec ts={0,0};s64 r=next-now_ns();if(r>0){ts.tv_sec=r/1000000000;ts.tv_nsec=r%1000000000;}ppoll(p,2,&ts,0);}else poll(p,2,-1);
    if(p[1].revents){int c=accept(ls,0,0);if(c>=0){if(lc>=0)close(lc);lc=c;signal(13,(void*)1);}}}}
