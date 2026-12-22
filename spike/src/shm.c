#include "common.h"
u8*shm_map(size_t*len){*len=strtoull(getenv("SHM_LEN")?:"67108864",0,0);int f=open(getenv("SHM_DEV")?:"/dev/dax0.0",O_RDWR);if(f<0)die("shm open");const char*pa=getenv("SHM_PHYS");void*m=mmap(0,*len,PROT_READ|PROT_WRITE,MAP_SHARED,f,pa?strtoull(pa,0,0):0);if(m==MAP_FAILED)die("shm mmap");return m;}
