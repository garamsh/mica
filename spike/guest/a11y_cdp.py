# Question 5: Chromium's own accessibility tree over CDP. Times the first full tree and the way from a
# DOM change to an update event. Usage: a11y_cdp.py <page url> <updates>
import asyncio, json, sys, time, urllib.request, websockets
def pct(v, p): v = sorted(v); return v[min(len(v) - 1, int(len(v) * p / 100))]
async def main(url, n):
    for _ in range(300):
        try: t = [x for x in json.load(urllib.request.urlopen("http://127.0.0.1:9222/json")) if x["type"] == "page"]
        except OSError: t = None
        if t: break
        time.sleep(.1)
    async with websockets.connect(t[0]["webSocketDebuggerUrl"], max_size=None) as ws:
        ident, evs = 0, []
        async def call(m, **p):
            nonlocal ident; ident += 1; me = ident
            await ws.send(json.dumps({"id": me, "method": m, "params": p}))
            while True:
                r = json.loads(await ws.recv())
                if r.get("id") == me: return r.get("result", r)
                evs.append((time.perf_counter(), r))
        await call("Page.enable"); await call("Page.navigate", url=url)
        while not any(e[1].get("method") == "Page.loadEventFired" for e in evs): evs.append((time.perf_counter(), json.loads(await ws.recv())))
        t0 = time.perf_counter(); await call("Accessibility.enable"); r = await call("Accessibility.getFullAXTree"); t1 = time.perf_counter()
        print(f"cdp first tree {1e3*(t1-t0):.1f} ms nodes={len(r['nodes'])} bytes={len(json.dumps(r))}")
        w = []
        for _ in range(20): t0 = time.perf_counter(); await call("Accessibility.getFullAXTree"); w.append(1e3 * (time.perf_counter() - t0))
        print(f"cdp whole tree again p50={pct(w,50):.1f} p99={pct(w,99):.1f} ms")
        await call("Runtime.evaluate", expression="document.querySelector('h1').setAttribute('aria-label','x0')")
        await call("Accessibility.getRootAXNode"); q = await call("Runtime.evaluate", expression="document.querySelector('h1')")
        await call("Accessibility.queryAXTree", objectId=q["result"]["objectId"]); lat = []; lost = 0
        for i in range(n):
            evs.clear(); tag = f"mark{i}"; t0 = time.perf_counter()
            await call("Runtime.evaluate", expression=f"document.querySelector('h1').setAttribute('aria-label','{tag}')"); got = None
            for tt, e in evs:
                if e.get("method") == "Accessibility.nodesUpdated" and tag in json.dumps(e): got = tt
            while not got and time.perf_counter() - t0 < 2:
                try: e = json.loads(await asyncio.wait_for(ws.recv(), 2))
                except asyncio.TimeoutError: break
                if e.get("method") == "Accessibility.nodesUpdated" and tag in json.dumps(e): got = time.perf_counter()
            if got: lat.append(1e3 * (got - t0))
            else: lost += 1
            await asyncio.sleep(.05)
        if lat: print(f"cdp update event n={len(lat)} lost={lost} p50={pct(lat,50):.1f} p99={pct(lat,99):.1f} ms")
        else: print("cdp update event: none arrived")
asyncio.run(main(sys.argv[1], int(sys.argv[2])))
