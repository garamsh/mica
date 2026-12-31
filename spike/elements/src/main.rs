use futures_util::{StreamExt, stream};
use std::{collections::HashMap, time::Instant};
use zbus::{Connection, connection, zvariant::{OwnedObjectPath, OwnedValue}};
type Ref = (String, OwnedObjectPath);
type Item = (Ref, Ref, Ref, i32, i32, Vec<String>, String, u32, String, Vec<u32>);
const A: &str = "org.a11y.atspi.Accessible";
const P: &str = "org.freedesktop.DBus.Properties";
#[derive(Debug, Clone)]
struct Node { children: Vec<Ref>, role: u32, name: String, state: u64, comp: bool }
async fn call<R: serde_like::D>(b: &Connection, r: &Ref, i: &str, m: &str, body: &(impl zbus::export::serde::Serialize + zbus::zvariant::DynamicType)) -> zbus::Result<R> {
    b.call_method(Some(r.0.as_str()), r.1.as_str(), Some(i), m, body).await?.body().deserialize()
}
mod serde_like { pub trait D: for<'d> zbus::zvariant::DynamicDeserialize<'d> {} impl<T: for<'d> zbus::zvariant::DynamicDeserialize<'d>> D for T {} }
async fn node(b: &Connection, r: &Ref) -> zbus::Result<Node> {
    let _ = call::<HashMap<String, String>>(b, r, A, "GetAttributes", &()).await;
    let (c, ro, s, i, n) = futures_util::join!(call::<Vec<Ref>>(b, r, A, "GetChildren", &()), call::<u32>(b, r, A, "GetRole", &()), call::<Vec<u32>>(b, r, A, "GetState", &()),
        call::<Vec<String>>(b, r, A, "GetInterfaces", &()), call::<OwnedValue>(b, r, P, "Get", &(A, "Name")));
    let s = s?;
    Ok(Node { children: c?, role: ro?, state: s[0] as u64 | (s[1] as u64) << 32, comp: i?.iter().any(|x| x.ends_with("Component")), name: n?.try_into().unwrap_or_default() })
}
async fn walk(b: &Connection, root: Ref, at_once: usize, shown: bool) -> HashMap<Ref, Node> {
    let mut all = HashMap::new(); let mut level = vec![root];
    while !level.is_empty() {
        let got: Vec<_> = stream::iter(level).map(|r| async move { let n = node(b, &r).await; (r, n) }).buffer_unordered(at_once).collect().await;
        level = vec![];
        for (r, n) in got { match n { Ok(n) if shown && n.role != 75 && n.state >> 25 & 1 == 0 => { all.insert(r, Node { children: vec![], ..n }); } Ok(n) => { for c in &n.children { if !all.contains_key(c) { level.push(c.clone()) } } all.insert(r, n); } Err(e) => eprintln!("{r:?} {e}") } }
    }
    all
}
async fn extents(b: &Connection, all: &[Ref], kind: u32, at_once: usize) -> Vec<(Ref, (i32, i32, i32, i32))> {
    stream::iter(all.to_vec()).map(|r| async move { let e = call::<(i32, i32, i32, i32)>(b, &r, "org.a11y.atspi.Component", "GetExtents", &(kind,)).await.unwrap_or((-1, -1, -1, -1)); (r, e) }).buffer_unordered(at_once).collect().await
}
fn ms(t: Instant) -> u128 { t.elapsed().as_millis() }
fn main() -> zbus::Result<()> { zbus::block_on(run()) }
async fn events(b: &Connection) -> zbus::Result<()> {
    for e in ["object:property-change:accessible-name", "object:text-changed", "object:children-changed", "object:state-changed", "object:bounds-changed", "object:visible-data-changed", "document:load-complete"] {
        let reg: Ref = ("org.a11y.atspi.Registry".into(), "/org/a11y/atspi/registry".try_into().unwrap());
        call::<()>(b, &reg, "org.a11y.atspi.Registry", "RegisterEvent", &(e,)).await.or_else(|x| { println!("{e}: {x}"); Ok::<(), zbus::Error>(()) })?;
    }
    let rule = zbus::MatchRule::builder().msg_type(zbus::message::Type::Signal).interface("org.a11y.atspi.Event.Object")?.build();
    let mut s = zbus::MessageStream::for_match_rule(rule, b, Some(4096)).await?;
    let (t, mut n, mut lat) = (Instant::now(), HashMap::<String, usize>::new(), vec![]);
    while t.elapsed().as_secs() < 15 {
        let Some(Ok(m)) = s.next().await else { break };
        *n.entry(m.header().member().map(|x| x.to_string()).unwrap_or_default()).or_default() += 1;
        let text = format!("{:?}", m.body().deserialize::<zbus::zvariant::Structure>());
        if let Some(i) = text.find("T=") { let sent: f64 = text[i + 2..].split(';').next().unwrap().parse().unwrap_or(0.0); let now = std::time::SystemTime::now().duration_since(std::time::UNIX_EPOCH).unwrap().as_secs_f64() * 1e3; lat.push(now - sent) }
    }
    lat.sort_by(f64::total_cmp);
    println!("events {n:?}; from the change to its event: {} p50 {:?} max {:?}", lat.len(), lat.get(lat.len() / 2), lat.last());
    Ok(())
}
async fn act(b: &Connection, apps: &[Ref]) -> zbus::Result<()> {
    for app in apps {
        for round in 0..4 {
            let all = walk(b, app.clone(), 64, false).await;
            let text = |r: Ref| async move { call::<String>(b, &r, "org.a11y.atspi.Text", "GetText", &(0i32, -1i32)).await };
            println!("  {round} {} nodes", all.len());
            for (r, n) in &all {
                if n.role == 83 && (n.name.starts_with("x") || n.name.starts_with("press")) { println!("  {round} heading {:?}", n.name) }
                if n.name == "Name" {
                    println!("  {round} field {:?} state {:x}", text(r.clone()).await, n.state);
                    if round == 2 {
                        println!("    focus {:?}", call::<bool>(b, r, "org.a11y.atspi.Component", "GrabFocus", &()).await);
                        println!("    set {:?}", call::<bool>(b, r, "org.a11y.atspi.EditableText", "SetTextContents", &("hello",)).await);
                    }
                }
                if n.name == "Press me" && round == 2 { println!("    press {:?}", call::<bool>(b, r, "org.a11y.atspi.Action", "DoAction", &(0i32,)).await) }
                if n.name == "Pass" { println!("  {round} password role {} {:?}", n.role, text(r.clone()).await) }
            }
            std::thread::sleep(std::time::Duration::from_secs(1));
        }
    }
    Ok(())
}
async fn run() -> zbus::Result<()> {
    let addr = std::env::var("AT_SPI_BUS_ADDRESS").unwrap();
    let b = connection::Builder::address(addr.as_str())?.build().await?;
    if std::env::args().nth(1).as_deref() == Some("events") { return events(&b).await }
    let root: Ref = ("org.a11y.atspi.Registry".into(), "/org/a11y/atspi/accessible/root".try_into().unwrap());
    let apps: Vec<Ref> = call(&b, &root, A, "GetChildren", &()).await?;
    if std::env::args().nth(1).as_deref() == Some("act") { return act(&b, &apps).await }
    for app in apps {
        let tk: OwnedValue = call(&b, &app, P, "Get", &("org.a11y.atspi.Application", "ToolkitName")).await?;
        let ver: OwnedValue = call(&b, &app, P, "Get", &("org.a11y.atspi.Application", "Version")).await?;
        println!("app {} {tk:?} {ver:?}", app.0);
        for round in 0..3 {
            if round > 0 { std::thread::sleep(std::time::Duration::from_secs(2)) }
            let t = Instant::now();
            let cache = (app.0.clone(), OwnedObjectPath::try_from("/org/a11y/atspi/cache").unwrap());
            match call::<Vec<Item>>(&b, &cache, "org.a11y.atspi.Cache", "GetItems", &()).await { Ok(i) => println!("  {round} cache {} items {} ms", i.len(), ms(t)), Err(e) => println!("  {round} cache {e} {} ms", ms(t)) }
            for (at_once, shown) in [(1, false), (64, false), (64, true)] {
                let t = Instant::now(); let all = walk(&b, app.clone(), at_once, shown).await; let w = ms(t);
                let with: Vec<Ref> = all.iter().filter(|(_, n)| n.comp && (!shown || n.state >> 25 & 1 == 1)).map(|(r, _)| r.clone()).collect();
                let t = Instant::now(); let e = extents(&b, &with, 0, at_once).await;
                let mut roles: HashMap<u32, usize> = HashMap::new(); for n in all.values() { *roles.entry(n.role).or_default() += 1 }
                let mut roles: Vec<_> = roles.into_iter().collect(); roles.sort_by_key(|r| std::cmp::Reverse(r.1)); roles.truncate(8);
                println!("  {round} walk {} nodes, {at_once} at once, shown only {shown}: {w} ms; extents of {} {} ms; roles {roles:?}", all.len(), with.len(), ms(t));
                if round == 0 && at_once == 64 && shown { for (r, x) in e.iter() { let n = &all[r]; if (n.role == 43 || n.role == 79) && !n.name.is_empty() { println!("    {} {:?} {x:?} {:x}", n.role, n.name, n.state) } } }
            }
        }
    }
    Ok(())
}
