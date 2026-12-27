//! Plugins: the layers merged over `/usr`, `/opt` and `/etc` of a running guest, and the services
//! they start (ADR 0122 item 4). `ApplyPlugins` names the whole list; this module works out what
//! changes and does it in the one order that keeps a running process's files: mount the new
//! layers, check them, stop the services that leave, swap each tree's overlay, detach the layers no
//! longer named, start the services that arrive.

use std::collections::{HashMap, HashSet};
use std::io;
use std::path::PathBuf;
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::{Arc, Mutex};
use std::time::Duration;

use nix::sys::signal::Signal;
use tokio::sync::oneshot;

use crate::boot::ENTRYPOINT;
use crate::error::Error;
use crate::exec::{Execs, lock};
use crate::init::failure_line;
use crate::system::{Console, Layers, MERGED_TREES};
use crate::uuid::Uuid;
use crate::v1alpha1::{
    self as proto, ExecRecord, ExecRequest, ExecStatus, RestartPolicy, RunningService,
};

/// The most plugins one list names.
pub(crate) const MAX_PLUGINS: usize = 32;
/// The most services one plugin starts.
const MAX_SERVICES: usize = 8;
/// The most bytes of a plugin's or a service's name.
const MAX_NAME_BYTES: usize = 63;
/// The start of every exec ID a service runs under, which a client's exec may not take.
pub(crate) const SERVICE_PREFIX: &str = "service/";
/// How long a service has to end after `SIGTERM` before it is killed.
const STOP_GRACE: Duration = Duration::from_secs(10);
/// How long a service that ended waits to be started again: the first time, and at most, as each
/// end in a row doubles it.
const FIRST_WAIT: Duration = Duration::from_millis(250);
const LONGEST_WAIT: Duration = Duration::from_secs(30);
/// How long a service has to have run for its end to count as the first in a row.
const SOUND: Duration = Duration::from_secs(60);
/// Where a layer may say which base it is for, as systemd-sysext reads it, followed by the
/// plugin's name.
const EXTENSION_RELEASE: [&str; 2] = [
    "usr/lib/extension-release.d/extension-release.",
    "etc/extension-release.d/extension-release.",
];

/// The base a plugin was built for, or the guest's own.
#[derive(Debug, Clone, PartialEq, Eq)]
pub(crate) struct Base {
    /// os-release's `ID`.
    pub(crate) os_id: String,
    /// os-release's `VERSION_ID`.
    pub(crate) os_version_id: String,
    /// The OCI name of the architecture.
    pub(crate) architecture: String,
}

/// A command a plugin runs while it is merged.
#[derive(Debug, Clone, PartialEq, Eq)]
pub(crate) struct Service {
    name: String,
    argv: Vec<String>,
    restart: Restart,
}

/// When a service that ended is started again.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum Restart {
    No,
    OnFailure,
    Always,
}

impl Restart {
    /// Whether a run that ended so is followed by another.
    fn after(self, end: &ExecRecord) -> bool {
        match self {
            Self::No => false,
            Self::OnFailure => {
                end.status() != ExecStatus::Exited || end.exit_code != 0 || end.term_signal != 0
            }
            Self::Always => true,
        }
    }
}

/// A plugin as `ApplyPlugins` names it.
#[derive(Debug, Clone, PartialEq, Eq)]
pub(crate) struct Plugin {
    name: String,
    /// The EROFS holding `usr/` and `opt/`.
    usr: Uuid,
    /// The EROFS holding `etc/`, when the plugin has one.
    etc: Option<Uuid>,
    base: Base,
    services: Vec<Service>,
}

impl Plugin {
    /// The layers of the plugin, the usr layer first.
    fn layers(&self) -> impl Iterator<Item = Uuid> + '_ {
        std::iter::once(self.usr).chain(self.etc)
    }

    /// Whether `other` is the same plugin but for its services.
    fn same_files(&self, other: &Self) -> bool {
        (&self.name, self.usr, self.etc, &self.base)
            == (&other.name, other.usr, other.etc, &other.base)
    }

    /// The layer whose `tree` is merged, if the plugin has one for it.
    fn layer_for(&self, tree: &str) -> Option<Uuid> {
        if tree == "etc" {
            self.etc
        } else {
            Some(self.usr)
        }
    }
}

/// Refuse `name` unless it is 1 to 63 letters, digits, `-`, `_` or `.`.
fn check_name(what: &str, name: &str) -> Result<(), Error> {
    if name.is_empty()
        || name.len() > MAX_NAME_BYTES
        || !name
            .bytes()
            .all(|byte| byte.is_ascii_alphanumeric() || b"-_.".contains(&byte))
    {
        return Err(Error::Invalid(format!(
            "{what} {name:?} is not 1 to {MAX_NAME_BYTES} letters, digits, '-', '_' or '.'"
        )));
    }
    Ok(())
}

/// The plugins of a request, in its order, refused as invalid when it is malformed.
pub(crate) fn parse(request: proto::ApplyPluginsRequest) -> Result<Vec<Plugin>, Error> {
    if request.plugins.len() > MAX_PLUGINS {
        return Err(Error::Invalid(format!(
            "{} plugins are listed; the most is {MAX_PLUGINS}",
            request.plugins.len()
        )));
    }
    let mut names = HashSet::new();
    let mut layers = HashSet::new();
    let mut plugins = Vec::with_capacity(request.plugins.len());
    for plugin in request.plugins {
        check_name("plugin", &plugin.name)?;
        if !names.insert(plugin.name.clone()) {
            return Err(Error::Invalid(format!(
                "plugin {} is listed twice",
                plugin.name
            )));
        }
        let usr = Uuid::parse(&plugin.usr_layer_uuid)?;
        let etc = (!plugin.etc_layer_uuid.is_empty())
            .then(|| Uuid::parse(&plugin.etc_layer_uuid))
            .transpose()?;
        for layer in std::iter::once(usr).chain(etc) {
            if !layers.insert(layer) {
                return Err(Error::Invalid(format!(
                    "layer {layer} of plugin {} is named twice",
                    plugin.name
                )));
            }
        }
        let base = plugin
            .base
            .ok_or_else(|| Error::Invalid(format!("plugin {} names no base", plugin.name)))?;
        if base.os_id.is_empty() || base.architecture.is_empty() {
            return Err(Error::Invalid(format!(
                "plugin {} names no os ID or architecture",
                plugin.name
            )));
        }
        if plugin.services.len() > MAX_SERVICES {
            return Err(Error::Invalid(format!(
                "plugin {} has {} services; the most is {MAX_SERVICES}",
                plugin.name,
                plugin.services.len()
            )));
        }
        let mut service_names = HashSet::new();
        let mut services = Vec::with_capacity(plugin.services.len());
        for service in plugin.services {
            check_name("service", &service.name)?;
            if !service_names.insert(service.name.clone()) {
                return Err(Error::Invalid(format!(
                    "service {} of plugin {} is listed twice",
                    service.name, plugin.name
                )));
            }
            if service.argv.first().is_none_or(String::is_empty) {
                return Err(Error::Invalid(format!(
                    "service {} of plugin {} has no program",
                    service.name, plugin.name
                )));
            }
            let restart = match RestartPolicy::try_from(service.restart) {
                Ok(RestartPolicy::Unspecified | RestartPolicy::No) => Restart::No,
                Ok(RestartPolicy::OnFailure) => Restart::OnFailure,
                Ok(RestartPolicy::Always) => Restart::Always,
                Err(_) => {
                    return Err(Error::Invalid(format!(
                        "service {} of plugin {} has the unknown restart policy {}",
                        service.name, plugin.name, service.restart
                    )));
                }
            };
            services.push(Service {
                name: service.name,
                argv: service.argv,
                restart,
            });
        }
        plugins.push(Plugin {
            name: plugin.name,
            usr,
            etc,
            base: Base {
                os_id: base.os_id,
                os_version_id: base.os_version_id,
                architecture: base.architecture,
            },
            services,
        });
    }
    Ok(plugins)
}

/// The value of `key` in an os-release style text, unquoted; `None` when it is absent.
fn release_value(text: &str, key: &str) -> Option<String> {
    text.lines().find_map(|line| {
        let (name, value) = line.trim().split_once('=')?;
        (name == key).then(|| {
            value
                .trim_matches(|quote| quote == '"' || quote == '\'')
                .to_owned()
        })
    })
}

/// The OCI name of the architecture this agent was built for, which is the guest's.
pub(crate) fn guest_architecture() -> &'static str {
    match std::env::consts::ARCH {
        "x86_64" => "amd64",
        "aarch64" => "arm64",
        other => other,
    }
}

/// The guest's base: the image's own `os-release` and the agent's architecture.
pub(crate) fn guest_base(os_release: &str, architecture: &str) -> Base {
    Base {
        os_id: release_value(os_release, "ID").unwrap_or_default(),
        os_version_id: release_value(os_release, "VERSION_ID").unwrap_or_default(),
        architecture: architecture.to_owned(),
    }
}

/// Whether systemd's name for an architecture, as `ARCHITECTURE=` writes it, is `oci`'s.
fn same_architecture(systemd: &str, oci: &str) -> bool {
    systemd == oci
        || matches!(
            (systemd, oci),
            ("x86-64", "amd64") | ("arm64" | "aarch64", "arm64")
        )
}

/// Why `plugin` may not be merged into a guest of `guest`, given the extension-release texts its
/// layers carry, or `None` when it may.
pub(crate) fn refusal(plugin: &Plugin, guest: &Base, releases: &[String]) -> Option<String> {
    let built = &plugin.base;
    if built.os_id != guest.os_id || built.os_version_id != guest.os_version_id {
        return Some(format!(
            "it was built for {} {}, and the image is {} {}",
            built.os_id, built.os_version_id, guest.os_id, guest.os_version_id
        ));
    }
    if built.architecture != guest.architecture {
        return Some(format!(
            "it was built for {}, and the guest is {}",
            built.architecture, guest.architecture
        ));
    }
    for release in releases {
        let id = release_value(release, "ID").unwrap_or_default();
        if id != "_any" && id != guest.os_id {
            return Some(format!(
                "its extension-release names ID {id:?}, and the image is {}",
                guest.os_id
            ));
        }
        if let Some(version) = release_value(release, "VERSION_ID")
            && id != "_any"
            && version != guest.os_version_id
        {
            return Some(format!(
                "its extension-release names VERSION_ID {version:?}, and the image is {}",
                guest.os_version_id
            ));
        }
        if let Some(architecture) = release_value(release, "ARCHITECTURE")
            && !same_architecture(&architecture, &guest.architecture)
        {
            return Some(format!(
                "its extension-release names ARCHITECTURE {architecture:?}, and the guest is {}",
                guest.architecture
            ));
        }
    }
    None
}

/// What a change acts with.
pub(crate) struct Context {
    pub(crate) layers: Arc<dyn Layers>,
    /// Where a failure goes that no caller is left to be told.
    pub(crate) console: Arc<dyn Console>,
    pub(crate) execs: Arc<Execs>,
    /// The run configuration's environment and working directory, which a service starts with.
    pub(crate) env: HashMap<String, String>,
    pub(crate) working_dir: String,
    /// The guest's architecture, by its OCI name.
    pub(crate) architecture: String,
}

/// Run a blocking call on the layers off the async threads.
async fn blocking<T: Send + 'static>(
    layers: &Arc<dyn Layers>,
    context: &str,
    work: impl FnOnce(&dyn Layers) -> io::Result<T> + Send + 'static,
) -> Result<T, Error> {
    let layers = layers.clone();
    let failed = |source| Error::Io {
        context: context.to_owned(),
        source,
    };
    tokio::task::spawn_blocking(move || work(layers.as_ref()))
        .await
        .map_err(|joined| failed(io::Error::other(joined)))?
        .map_err(failed)
}

/// How a service is started, the first time and again.
#[derive(Clone)]
struct Launch {
    execs: Arc<Execs>,
    /// The request, but for its exec ID.
    request: ExecRequest,
    /// The start of its exec IDs, which the number of the start ends.
    prefix: String,
    /// How many services were started, all together.
    starts: Arc<AtomicU64>,
}

impl Launch {
    /// Start it under the next exec ID, and answer the ID.
    fn start(&self) -> Result<String, Error> {
        let number = self.starts.fetch_add(1, Ordering::Relaxed) + 1;
        let exec_id = format!("{}{number}", self.prefix);
        let mut request = self.request.clone();
        request.exec_id.clone_from(&exec_id);
        self.execs.start(request, None)?;
        Ok(exec_id)
    }

    /// Start it again each time it ends as `restart` says, `now` being the run it is at, until the
    /// process whose root it runs in ended.
    async fn again(self, restart: Restart, now: Arc<Mutex<Run>>) {
        let mut last = None;
        loop {
            let ran = lock(&now).exec_id.clone();
            let began = tokio::time::Instant::now();
            let end = self.execs.wait(&ran).await.ok();
            if end.as_ref().is_some_and(|end| !restart.after(end)) {
                return;
            }
            let wait = wait_after(last, began.elapsed());
            tokio::time::sleep(wait).await;
            last = Some(wait);
            if !self.execs.running(ENTRYPOINT) {
                return;
            }
            if let Ok(next) = self.start() {
                {
                    let mut now = lock(&now);
                    now.exec_id = next;
                    now.restarts = now.restarts.saturating_add(1);
                    now.last_end = end;
                }
                // A service that ends for ever would leave a record each time.
                self.execs.forget(&ran);
            }
        }
    }
}

/// The run a service is at.
struct Run {
    exec_id: String,
    /// How many times it was started again.
    restarts: u32,
    /// How the run before ended.
    last_end: Option<ExecRecord>,
}

/// How long to wait before a start again, `last` being the wait before the run that ended after `ran`.
fn wait_after(last: Option<Duration>, ran: Duration) -> Duration {
    match last {
        Some(last) if ran < SOUND => LONGEST_WAIT.min(last * 2),
        _ => FIRST_WAIT,
    }
}

/// A service that was started.
struct Running {
    plugin: String,
    service: Service,
    now: Arc<Mutex<Run>>,
    /// What starts it again.
    again: Option<tokio::task::JoinHandle<()>>,
}

impl Running {
    fn told(&self) -> RunningService {
        let now = lock(&self.now);
        RunningService {
            plugin: self.plugin.clone(),
            service: self.service.name.clone(),
            exec_id: now.exec_id.clone(),
            restarts: now.restarts,
            last_end: now.last_end.clone(),
        }
    }

    /// Whether it is one that never ran, as when its program could not be started, and that
    /// nothing starts again.
    fn never_ran(&self, execs: &Execs) -> bool {
        self.again.is_none()
            && execs
                .record(&lock(&self.now).exec_id)
                .is_some_and(|record| record.status() == ExecStatus::NotStarted)
    }

    /// End it for good.
    async fn stop(mut self, execs: &Arc<Execs>) {
        if let Some(again) = self.again.take() {
            again.abort();
            let _ = again.await;
        }
        let exec_id = lock(&self.now).exec_id.clone();
        stop(execs, &exec_id).await;
    }
}

impl Drop for Running {
    fn drop(&mut self) {
        if let Some(again) = &self.again {
            again.abort();
        }
    }
}

/// Make `wanted` the plugins merged, once it is this call's turn.
///
/// The change runs to its end when the call is dropped part-way, as when its client is gone: else the
/// services it was stopping and the layers it mounted would be nobody's. The console then says why it
/// failed.
pub(crate) async fn apply(
    applied: &Arc<tokio::sync::Mutex<Applied>>,
    context: Context,
    wanted: Vec<Plugin>,
) -> Result<Vec<RunningService>, Error> {
    let mut turn = applied.clone().lock_owned().await;
    let (tell, told) = oneshot::channel();
    tokio::spawn(async move {
        let result = turn.apply(&context, wanted).await;
        if let Err(Err(failed)) = tell.send(result) {
            context
                .console
                .line(&failure_line("apply the plugins", failed));
        }
    });
    told.await.map_err(|gone| Error::Io {
        context: "apply the plugins".into(),
        source: io::Error::other(gone),
    })?
}

/// The plugins merged now, and their services.
#[derive(Default)]
pub(crate) struct Applied {
    plugins: Vec<Plugin>,
    /// Where each layer of `plugins` is mounted.
    mounted: HashMap<Uuid, PathBuf>,
    /// The services running for `plugins`, in their order.
    services: Vec<Running>,
    /// How many services have been started, which numbers the next one's exec ID.
    starts: Arc<AtomicU64>,
}

impl Applied {
    /// Make `wanted` the plugins merged, in its order, the first lowest, and answer the services
    /// that run for them. A repeat of the list applied starts the services that never ran, and changes
    /// nothing else. A failure leaves the list applied before, but for one of a service's start,
    /// which a repeat tries again.
    async fn apply(
        &mut self,
        context: &Context,
        wanted: Vec<Plugin>,
    ) -> Result<Vec<RunningService>, Error> {
        if wanted == self.plugins {
            self.run_services(context)?;
            return Ok(self.told());
        }
        let same_files = wanted.len() == self.plugins.len()
            && std::iter::zip(&wanted, &self.plugins).all(|(new, old)| new.same_files(old));
        if same_files {
            self.leave(context, &wanted).await;
            self.plugins = wanted;
            self.run_services(context)?;
            return Ok(self.told());
        }
        let mounted = self.mount_wanted(context, &wanted).await?;
        let mut dirs = self.mounted.clone();
        dirs.extend(mounted.iter().map(|(layer, dir)| (*layer, dir.clone())));
        if let Err(refused) = check(context, &wanted, &dirs).await {
            self.unmount(context, mounted.keys().copied()).await;
            return Err(refused);
        }

        self.leave(context, &wanted).await;
        if let Err(failed) = merge_all(context, &wanted, &dirs).await {
            // The trees go back to what was merged before, whose layers are still mounted, and
            // the services stopped for the change start again.
            let _ = merge_all(context, &self.plugins, &self.mounted).await;
            self.unmount(context, mounted.keys().copied()).await;
            self.run_services(context)?;
            return Err(failed);
        }

        let named: HashSet<Uuid> = wanted.iter().flat_map(Plugin::layers).collect();
        // In the order the plugins applied before name them, each one's usr layer first, so the
        // detaches come in one order and not in the map's.
        let unnamed: Vec<Uuid> = self
            .plugins
            .iter()
            .flat_map(Plugin::layers)
            .filter(|layer| !named.contains(layer) && self.mounted.contains_key(layer))
            .collect();
        self.unmount(context, unnamed.into_iter()).await;
        dirs.retain(|layer, _| named.contains(layer));
        self.mounted = dirs;
        self.plugins = wanted;
        self.run_services(context)?;
        Ok(self.told())
    }

    fn told(&self) -> Vec<RunningService> {
        self.services.iter().map(Running::told).collect()
    }

    /// Stop the services `wanted` does not have, the last started first. One stays whose plugin
    /// has the same files and names it as it is.
    async fn leave(&mut self, context: &Context, wanted: &[Plugin]) {
        let stays = |running: &Running| {
            let of =
                |plugins: &[Plugin]| plugins.iter().find(|p| p.name == running.plugin).cloned();
            match (of(&self.plugins), of(wanted)) {
                (Some(old), Some(new)) => {
                    new.same_files(&old) && new.services.contains(&running.service)
                }
                _ => false,
            }
        };
        let (kept, leaving): (Vec<_>, Vec<_>) = std::mem::take(&mut self.services)
            .into_iter()
            .partition(stays);
        self.services = kept;
        for running in leaving.into_iter().rev() {
            running.stop(&context.execs).await;
        }
    }

    /// Start each service of the plugins merged that was not started or never ran, and list them in
    /// the plugins' order. One that ran and ended is left ended. Every service is started that can be; the first failure is returned after.
    fn run_services(&mut self, context: &Context) -> Result<(), Error> {
        let (never, mut kept): (Vec<_>, Vec<_>) = std::mem::take(&mut self.services)
            .into_iter()
            .partition(|running| running.never_ran(&context.execs));
        for running in never {
            context.execs.forget(&lock(&running.now).exec_id);
        }
        let mut failure = None;
        for plugin in &self.plugins {
            for service in &plugin.services {
                let runs = |r: &Running| r.plugin == plugin.name && r.service == *service;
                if let Some(at) = kept.iter().position(runs) {
                    self.services.push(kept.remove(at));
                    continue;
                }
                match start(context, &self.starts, &plugin.name, service) {
                    Ok(started) => self.services.push(started),
                    Err(failed) => {
                        failure.get_or_insert(failed);
                    }
                }
            }
        }
        failure.map_or(Ok(()), Err)
    }

    /// Mount every layer of `wanted` not mounted yet, and answer those it mounted. A failure
    /// detaches what this call mounted.
    async fn mount_wanted(
        &self,
        context: &Context,
        wanted: &[Plugin],
    ) -> Result<HashMap<Uuid, PathBuf>, Error> {
        let mut mounted = HashMap::new();
        for layer in wanted.iter().flat_map(Plugin::layers) {
            if self.mounted.contains_key(&layer) {
                continue;
            }
            match blocking(
                &context.layers,
                &format!("mount layer {layer}"),
                move |layers| layers.mount(&layer),
            )
            .await
            {
                Ok(dir) => {
                    mounted.insert(layer, dir);
                }
                Err(failed) => {
                    self.unmount(context, mounted.keys().copied()).await;
                    return Err(failed);
                }
            }
        }
        Ok(mounted)
    }

    /// Detach every layer mounted for the plugins applied, once their root is gone.
    pub(crate) async fn release(&mut self, context: &Context) {
        self.services.clear();
        let layers: Vec<Uuid> = self.mounted.keys().copied().collect();
        self.unmount(context, layers.into_iter()).await;
        self.mounted.clear();
    }

    /// Detach `layers`, as far as each can be: a layer that does not detach is left mounted,
    /// unused.
    async fn unmount(&self, context: &Context, layers: impl Iterator<Item = Uuid>) {
        for layer in layers {
            let _ = blocking(&context.layers, "detach a layer", move |all| {
                all.unmount(&layer)
            })
            .await;
        }
    }
}

/// Refuse the first plugin of `wanted` built for another base than the guest's.
async fn check(
    context: &Context,
    wanted: &[Plugin],
    dirs: &HashMap<Uuid, PathBuf>,
) -> Result<(), Error> {
    let os_release = blocking(&context.layers, "read the image's os-release", |layers| {
        layers.image_os_release()
    })
    .await?;
    let guest = guest_base(&os_release, &context.architecture);
    for plugin in wanted {
        let mut releases = Vec::new();
        for (layer, path) in plugin.layers().zip(EXTENSION_RELEASE) {
            let Some(dir) = dirs.get(&layer).cloned() else {
                continue;
            };
            let relative = format!("{path}{}", plugin.name);
            let read = blocking(
                &context.layers,
                "read an extension-release",
                move |layers| layers.read(&dir, &relative),
            )
            .await?;
            releases.extend(read);
        }
        if let Some(reason) = refusal(plugin, &guest, &releases) {
            return Err(Error::PluginRefused {
                plugin: plugin.name.clone(),
                reason,
            });
        }
    }
    Ok(())
}

/// Merge each tree with the layers of `plugins`, the last plugin highest.
async fn merge_all(
    context: &Context,
    plugins: &[Plugin],
    dirs: &HashMap<Uuid, PathBuf>,
) -> Result<(), Error> {
    for tree in MERGED_TREES {
        let lowers: Vec<PathBuf> = plugins
            .iter()
            .rev()
            .filter_map(|plugin| plugin.layer_for(tree))
            .filter_map(|layer| dirs.get(&layer))
            .map(|dir| dir.join(tree))
            .collect();
        blocking(&context.layers, &format!("merge /{tree}"), move |layers| {
            layers.merge(tree, &lowers)
        })
        .await?;
    }
    Ok(())
}

/// Start `service` of `plugin`.
fn start(
    context: &Context,
    starts: &Arc<AtomicU64>,
    plugin: &str,
    service: &Service,
) -> Result<Running, Error> {
    let launch = Launch {
        execs: context.execs.clone(),
        request: ExecRequest {
            exec_id: String::new(),
            argv: service.argv.clone(),
            env: context.env.clone(),
            working_dir: context.working_dir.clone(),
            user: String::new(),
            stdin: false,
            timeout_seconds: 0,
            terminal: None,
            container: String::new(),
            hold_output: false,
            process_group: false,
            additional_gids: Vec::new(),
        },
        prefix: format!("{SERVICE_PREFIX}{plugin}/{}/", service.name),
        starts: starts.clone(),
    };
    let now = Arc::new(Mutex::new(Run {
        exec_id: launch.start()?,
        restarts: 0,
        last_end: None,
    }));
    let again = (service.restart != Restart::No)
        .then(|| tokio::spawn(launch.again(service.restart, now.clone())));
    Ok(Running {
        plugin: plugin.to_owned(),
        service: service.clone(),
        now,
        again,
    })
}

/// End the service running as `exec_id`: `SIGTERM`, then `SIGKILL` once `STOP_GRACE` has passed.
/// A service that has already ended is left as it is.
async fn stop(execs: &Arc<Execs>, exec_id: &str) {
    if execs.signal(exec_id, Signal::SIGTERM as i32).is_err() {
        return;
    }
    if tokio::time::timeout(STOP_GRACE, execs.wait(exec_id))
        .await
        .is_err()
    {
        let _ = execs.signal(exec_id, Signal::SIGKILL as i32);
        let _ = execs.wait(exec_id).await;
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn the_wait_doubles_to_the_longest_and_begins_again_after_a_long_run() {
        let short = SOUND - Duration::from_millis(1);
        let mut last = None;
        let mut waits = Vec::new();
        for _ in 0..9 {
            let wait = wait_after(last, short);
            waits.push(wait.as_millis());
            last = Some(wait);
        }
        assert_eq!(
            waits,
            [250, 500, 1000, 2000, 4000, 8000, 16000, 30000, 30000]
        );
        assert_eq!(wait_after(last, SOUND), FIRST_WAIT);
    }

    fn wire(name: &str, usr: &str) -> proto::Plugin {
        proto::Plugin {
            name: name.into(),
            usr_layer_uuid: usr.into(),
            etc_layer_uuid: String::new(),
            base: Some(proto::PluginBase {
                os_id: "debian".into(),
                os_version_id: "12".into(),
                architecture: "amd64".into(),
            }),
            services: vec![proto::PluginService {
                name: "daemon".into(),
                argv: vec!["/usr/bin/daemon".into()],
                restart: RestartPolicy::Unspecified.into(),
            }],
        }
    }

    const A: &str = "aaaaaaaa-0000-0000-0000-000000000001";
    const B: &str = "bbbbbbbb-0000-0000-0000-000000000001";

    fn parsed(plugins: Vec<proto::Plugin>) -> Result<Vec<Plugin>, Error> {
        parse(proto::ApplyPluginsRequest {
            plugins,
            container: String::new(),
        })
    }

    #[test]
    fn a_list_parses_in_its_order_and_a_malformed_one_is_refused_naming_why() {
        let list = parsed(vec![wire("node", A), wire("go", B)]).unwrap();
        assert_eq!(
            list.iter()
                .map(|plugin| plugin.name.as_str())
                .collect::<Vec<_>>(),
            ["node", "go"]
        );
        assert_eq!(list[0].etc, None);

        let mut no_base = wire("node", A);
        no_base.base = None;
        let mut no_program = wire("node", A);
        no_program.services[0].argv.clear();
        let mut twice = wire("node", A);
        twice.services.push(twice.services[0].clone());
        let mut unknown_policy = wire("node", A);
        unknown_policy.services[0].restart = 4;
        let mut same_layer = wire("node", A);
        same_layer.etc_layer_uuid = A.into();
        for (list, says) in [
            (vec![wire("node", A), wire("node", B)], "listed twice"),
            (vec![wire("node", A), wire("go", A)], "named twice"),
            (vec![same_layer], "named twice"),
            (vec![wire("no/slash", A)], "is not 1 to 63"),
            (vec![wire("", A)], "is not 1 to 63"),
            (vec![wire("node", "not-a-uuid")], "UUID"),
            (vec![no_base], "no base"),
            (vec![no_program], "no program"),
            (vec![unknown_policy], "unknown restart policy 4"),
            (vec![twice], "listed twice"),
            (
                (0..=MAX_PLUGINS).map(|_| wire("x", A)).collect(),
                "the most is 32",
            ),
        ] {
            let refused = parsed(list).unwrap_err();
            assert!(matches!(refused, Error::Invalid(_)), "{refused}");
            assert!(refused.to_string().contains(says), "{refused}");
        }
    }

    fn debian() -> Base {
        guest_base(
            "NAME=\"Debian GNU/Linux\"\nID=debian\nVERSION_ID=\"12\"\n",
            "amd64",
        )
    }

    #[test]
    fn the_guest_base_is_read_from_os_release_unquoted() {
        assert_eq!(
            debian(),
            Base {
                os_id: "debian".into(),
                os_version_id: "12".into(),
                architecture: "amd64".into(),
            }
        );
    }

    #[test]
    fn a_plugin_built_for_another_os_version_or_architecture_is_refused() {
        let plugin = parsed(vec![wire("node", A)]).unwrap().remove(0);
        assert_eq!(refusal(&plugin, &debian(), &[]), None);

        for (os_id, version, architecture, says) in [
            (
                "ubuntu",
                "12",
                "amd64",
                "built for debian 12, and the image is ubuntu 12",
            ),
            ("debian", "13", "amd64", "and the image is debian 13"),
            (
                "debian",
                "12",
                "arm64",
                "built for amd64, and the guest is arm64",
            ),
        ] {
            let guest = Base {
                os_id: os_id.into(),
                os_version_id: version.into(),
                architecture: architecture.into(),
            };
            let reason = refusal(&plugin, &guest, &[]).unwrap_or_default();
            assert!(reason.contains(says), "{reason}");
        }
    }

    #[test]
    fn an_extension_release_must_name_the_guests_base_in_either_architecture_naming() {
        let plugin = parsed(vec![wire("node", A)]).unwrap().remove(0);
        for fits in [
            "ID=debian\nVERSION_ID=12\nARCHITECTURE=x86-64\n",
            "ID=debian\nARCHITECTURE=amd64\n",
            "ID=_any\n",
        ] {
            assert_eq!(refusal(&plugin, &debian(), &[fits.into()]), None, "{fits}");
        }
        for (release, says) in [
            ("ID=fedora\n", "names ID \"fedora\""),
            ("ID=debian\nVERSION_ID=11\n", "names VERSION_ID \"11\""),
            (
                "ID=debian\nARCHITECTURE=arm64\n",
                "names ARCHITECTURE \"arm64\"",
            ),
            ("VERSION_ID=12\n", "names ID \"\""),
        ] {
            let reason = refusal(&plugin, &debian(), &[release.into()]).unwrap_or_default();
            assert!(reason.contains(says), "{release}: {reason}");
        }
    }
}
