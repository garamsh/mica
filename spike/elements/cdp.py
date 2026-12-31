import asyncio,json,time,urllib.request,websockets,collections
t=[x for x in json.load(urllib.request.build_opener(urllib.request.ProxyHandler({})).open("http://127.0.0.1:9333/json")) if x["type"]=="page"][0]
async def main():
  async with websockets.connect(t["webSocketDebuggerUrl"],max_size=None) as ws:
    ident=0; evs=collections.Counter()
    async def call(m,**p):
        nonlocal ident; ident+=1; me=ident
        await ws.send(json.dumps({"id":me,"method":m,"params":p}))
        while True:
            raw=await ws.recv(); r=json.loads(raw)
            if r.get("id")==me: return r.get("result",r),len(raw)
            evs[r["method"]]+=1
    await call("Accessibility.enable"); await call("DOM.enable")
    for _ in range(4):
        t0=time.perf_counter(); r,n=await call("Accessibility.getFullAXTree"); t1=time.perf_counter()
        d,dn=await call("DOMSnapshot.captureSnapshot",computedStyles=[]); t2=time.perf_counter()
        nodes=r["nodes"]; shown=[x for x in nodes if not x["ignored"]]
        print(f"ax {1e3*(t1-t0):.0f} ms {len(nodes)} nodes, {len(shown)} not ignored, {n} bytes; snapshot {1e3*(t2-t1):.0f} ms {dn} bytes")
    print(collections.Counter(x["role"]["value"] for x in shown).most_common(12))
    b=[x for x in shown if x["role"]["value"]=="button"][0]; print(json.dumps(b)[:900])
    q,_=await call("DOM.getContentQuads",backendNodeId=b["backendDOMNodeId"]); print(q)
    t0=time.perf_counter()
    await asyncio.sleep(3); print(dict(evs))
asyncio.run(main())
