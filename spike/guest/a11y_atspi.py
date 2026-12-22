# Question 5: the same page over AT-SPI (D-Bus). The page changes its h1's label every 200 ms with the
# time in it (see a11y.html), so an event's age is read from its text. Usage: a11y_atspi.py <seconds>
import sys, time, gi
gi.require_version("Atspi", "2.0")
from gi.repository import Atspi, GLib
def pct(v, p): v = sorted(v); return v[min(len(v) - 1, int(len(v) * p / 100))]
Atspi.init()
def app():
    d = Atspi.get_desktop(0)
    for i in range(d.get_child_count()):
        a = d.get_child_at_index(i)
        if a and "hrom" in (a.get_name() or ""): return a
def walk(n):
    c = 1; n.get_name(); n.get_role()
    for i in range(n.get_child_count()):
        k = n.get_child_at_index(i)
        if k: c += walk(k)
    return c
def doc(n, depth=0):
    if n.get_role() == Atspi.Role.DOCUMENT_WEB: return n
    if depth > 25: return None
    for i in range(n.get_child_count()):
        k = n.get_child_at_index(i); r = k and doc(k, depth + 1)
        if r: return r
t = time.time(); a = None
while not a and time.time() - t < 30: a = app(); time.sleep(.05)
print("atspi app found" if a else "atspi: no application"); d = None; t = time.time()
while a and not d and time.time() - t < 20: d = doc(a); time.sleep(.05)
if not d: print("atspi: no document"); sys.exit()
time.sleep(2)
for name in ("first", "second"):
    t0 = time.perf_counter(); n = walk(d); print(f"atspi {name} whole tree, node by node {1e3*(time.perf_counter()-t0):.0f} ms nodes={n}")
t0 = time.perf_counter(); r = Atspi.Collection.get_matches(d.get_collection_iface(), Atspi.MatchRule.new(Atspi.StateSet.new([]), Atspi.CollectionMatchType.ALL, None, Atspi.CollectionMatchType.ALL, [Atspi.Role.LINK], Atspi.CollectionMatchType.ANY, None, Atspi.CollectionMatchType.ALL, False), Atspi.CollectionSortOrder.CANONICAL, 0, True) if d.get_collection_iface() else []
print(f"atspi collection of links {1e3*(time.perf_counter()-t0):.0f} ms n={len(r)}")
lat = []
def ev(e):
    try: v = str(e.any_data); i = v.find("T="); lat.append(time.time() * 1e3 - float(v[i + 2:].split("'")[0])) if i >= 0 else None
    except Exception as x: print(x)
L = Atspi.EventListener.new(ev)
for k in ("object:property-change:accessible-name", "object:text-changed", "object:children-changed"): L.register(k)
GLib.timeout_add_seconds(int(sys.argv[1]), Atspi.event_quit); Atspi.event_main()
print(f"atspi update event n={len(lat)} p50={pct(lat,50):.1f} p99={pct(lat,99):.1f} ms" if lat else "atspi update event: none arrived")
