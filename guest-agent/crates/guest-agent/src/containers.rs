//! The containers of a Pod-form guest (ADR 0193 item 3): each made over its image in a root of
//! its own, its process the exec record `entrypoint` of an exec table of its own, stopped and
//! deleted on the client's call and never restarted by the agent.

use std::collections::{HashMap, HashSet};
use std::fs;
use std::io;
use std::path::{Path, PathBuf};
use std::sync::{Arc, Mutex, OnceLock};
use std::time::Duration;

use nix::sys::signal::Signal;

use crate::boot::ENTRYPOINT;
use crate::description::{BootFile, NetworkConfig, check_path, parse_files};
use crate::error::Error;
use crate::exec::{self, Execs, lock};
use crate::plugins::{self, Applied, Plugin};
use crate::probes::{self, ProbeSpec, Probes, parse_probes};
use crate::restore::take_machine_id;
use crate::system::{Console, Layers, Medium, Pod, Sandbox, VolumeSpec};
use crate::user::{UserSpec, with_groups};
use crate::uuid::Uuid;
use crate::v1alpha1::{
    self as proto, ContainerState, ExecRequest, ExecStatus, Ids, RunningService, TerminalSize,
};

/// The most volumes a Pod has.
const MAX_VOLUMES: usize = 64;
/// The most bytes of a container's name.
const MAX_NAME_BYTES: usize = 128;

/// The capabilities by number, as capabilities(7) names them without the `CAP_` prefix.
const CAPABILITIES: [&str; 41] = [
    "CHOWN",
    "DAC_OVERRIDE",
    "DAC_READ_SEARCH",
    "FOWNER",
    "FSETID",
    "KILL",
    "SETGID",
    "SETUID",
    "SETPCAP",
    "LINUX_IMMUTABLE",
    "NET_BIND_SERVICE",
    "NET_BROADCAST",
    "NET_ADMIN",
    "NET_RAW",
    "IPC_LOCK",
    "IPC_OWNER",
    "SYS_MODULE",
    "SYS_RAWIO",
    "SYS_CHROOT",
    "SYS_PTRACE",
    "SYS_PACCT",
    "SYS_ADMIN",
    "SYS_BOOT",
    "SYS_NICE",
    "SYS_RESOURCE",
    "SYS_TIME",
    "SYS_TTY_CONFIG",
    "MKNOD",
    "LEASE",
    "AUDIT_WRITE",
    "AUDIT_CONTROL",
    "SETFCAP",
    "MAC_OVERRIDE",
    "MAC_ADMIN",
    "SYSLOG",
    "WAKE_ALARM",
    "BLOCK_SUSPEND",
    "AUDIT_READ",
    "PERFMON",
    "BPF",
    "CHECKPOINT_RESTORE",
];

/// The capabilities a container keeps when its request names none: containerd's default set, so
/// an unset field never keeps `SYS_ADMIN` and the like.
const DEFAULT_CAPABILITIES: [&str; 14] = [
    "CHOWN",
    "DAC_OVERRIDE",
    "FSETID",
    "FOWNER",
    "MKNOD",
    "NET_RAW",
    "SETGID",
    "SETUID",
    "SETFCAP",
    "SETPCAP",
    "NET_BIND_SERVICE",
    "SYS_CHROOT",
    "KILL",
    "AUDIT_WRITE",
];

/// A volume bound into a container, parsed.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct VolumeMount {
    /// The name of one of the Pod's volumes.
    pub volume: String,
    /// The absolute, clean path in the container's root.
    pub path: String,
    /// The relative, clean path under the volume bound in its place; empty for its root.
    pub sub_path: String,
    /// Whether the bind is read-only.
    pub read_only: bool,
}

/// A container as `CreateContainer` describes it, parsed at the boundary.
#[derive(Debug, Clone, PartialEq)]
pub struct ContainerSpec {
    /// The client's name for it, which names its directories.
    pub name: String,
    /// Its name in its Pod.
    pub kubernetes_name: String,
    /// The filesystem UUID of its image's EROFS.
    pub image: Uuid,
    /// Its image's digest, as the client gave it.
    pub image_digest: String,
    /// Its process's command line; never empty.
    pub argv: Vec<String>,
    /// Its process's whole environment.
    pub env: HashMap<String, String>,
    /// The user its process runs as; `None` is root.
    pub user: Option<UserSpec>,
    /// The working directory in its root; empty is `/`.
    pub working_dir: String,
    /// The files placed over its root.
    pub files: Vec<BootFile>,
    /// The probes run against its process.
    pub probes: Vec<ProbeSpec>,
    /// The capabilities its process keeps, by number: those named, or [`DEFAULT_CAPABILITIES`]
    /// when the request names none.
    pub capabilities: Vec<u8>,
    /// Its cgroup's CPU bound in thousandths of a vCPU; 0 for none.
    pub cpu_millis: u64,
    /// Its cgroup's memory bound in bytes; 0 for none.
    pub memory_bytes: u64,
    /// Its writable layer's project quota in bytes; 0 for none.
    pub writable_layer_bytes: u64,
    /// The size of the terminal its process runs on, if it runs on one.
    pub terminal: Option<TerminalSize>,
    /// Whether its process gets a pipe for stdin.
    pub stdin: bool,
    /// The volumes bound into it.
    pub mounts: Vec<VolumeMount>,
    /// Whether its process starts with `no_new_privs`.
    pub no_new_privileges: bool,
    /// Whether its root is mounted read-only.
    pub read_only_root: bool,
    /// Supplementary groups of its process beside those its user's name brings.
    pub additional_gids: Vec<u32>,
}

/// Why `name` cannot name a container: it names its directories, so it is 1 to 128 bytes of
/// letters, digits, `-`, `_` and `.`, not starting with `.`.
fn check_name(name: &str) -> Result<(), Error> {
    let fits = !name.is_empty()
        && name.len() <= MAX_NAME_BYTES
        && !name.starts_with('.')
        && name
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || matches!(b, b'-' | b'_' | b'.'));
    if fits {
        Ok(())
    } else {
        Err(Error::Invalid(format!(
            "container name {name:?} is not 1 to {MAX_NAME_BYTES} bytes of letters, digits, '-', '_' and '.' not starting with '.'"
        )))
    }
}

/// The number of the capability `name`, with or without the `CAP_` prefix, in any case.
fn capability(name: &str) -> Result<u8, Error> {
    let upper = name.to_ascii_uppercase();
    let bare = upper.strip_prefix("CAP_").unwrap_or(&upper);
    CAPABILITIES
        .iter()
        .position(|known| *known == bare)
        .and_then(|number| u8::try_from(number).ok())
        .ok_or_else(|| Error::Invalid(format!("{name:?} is not a capability")))
}

/// Whether `path` is empty or a relative, clean path.
fn clean_relative(path: &str) -> bool {
    path.is_empty()
        || (!path.contains('\0')
            && path
                .split('/')
                .all(|part| !part.is_empty() && part != "." && part != ".."))
}

impl ContainerSpec {
    /// Parse a request, refusing a mount of a volume that is not among `volumes`.
    pub(crate) fn parse(
        request: proto::CreateContainerRequest,
        volumes: &[VolumeSpec],
    ) -> Result<Self, Error> {
        check_name(&request.name)?;
        let argv: Vec<String> = request.command.into_iter().chain(request.args).collect();
        if argv.is_empty() {
            return Err(Error::Invalid("command and args are both empty".into()));
        }
        if !request.working_dir.is_empty() && !request.working_dir.starts_with('/') {
            return Err(Error::Invalid("working_dir is not an absolute path".into()));
        }
        if let Some(size) = &request.terminal {
            crate::terminal::window(size)?;
        }
        let capabilities = match &request.capabilities {
            Some(kept) => kept
                .names
                .iter()
                .map(|name| capability(name))
                .collect::<Result<Vec<_>, _>>()?,
            None => DEFAULT_CAPABILITIES
                .iter()
                .map(|name| capability(name))
                .collect::<Result<Vec<_>, _>>()?,
        };
        let mut mounts = Vec::with_capacity(request.mounts.len());
        for mount in request.mounts {
            if !volumes.iter().any(|volume| volume.name == mount.volume) {
                return Err(Error::Invalid(format!(
                    "mount of {:?} names no volume of the Pod",
                    mount.volume
                )));
            }
            check_path(&mount.path)
                .map_err(|why| Error::Invalid(format!("mount path {:?} {why}", mount.path)))?;
            if !clean_relative(&mount.sub_path) {
                return Err(Error::Invalid(format!(
                    "mount sub_path {:?} is not a relative, clean path",
                    mount.sub_path
                )));
            }
            mounts.push(VolumeMount {
                volume: mount.volume,
                path: mount.path,
                sub_path: mount.sub_path,
                read_only: mount.read_only,
            });
        }
        Ok(Self {
            name: request.name,
            kubernetes_name: request.kubernetes_name,
            image: Uuid::parse(&request.image_uuid)?,
            image_digest: request.image_digest,
            argv,
            env: request.env,
            user: UserSpec::parse(&request.user)?,
            working_dir: request.working_dir,
            files: parse_files(request.files)?,
            probes: parse_probes(request.probes)?,
            capabilities,
            cpu_millis: request.cpu_millis,
            memory_bytes: request.memory_bytes,
            writable_layer_bytes: request.writable_layer_bytes,
            terminal: request.terminal,
            stdin: request.stdin,
            mounts,
            no_new_privileges: request.no_new_privileges,
            read_only_root: request.read_only_root,
            additional_gids: request.additional_gids,
        })
    }
}

/// Parse a Pod's volumes, refusing a malformed one, a name given twice or more than 64.
pub(crate) fn parse_volumes(volumes: Vec<proto::Volume>) -> Result<Vec<VolumeSpec>, Error> {
    if volumes.len() > MAX_VOLUMES {
        return Err(Error::Invalid(format!(
            "{} volumes are listed; the most is {MAX_VOLUMES}",
            volumes.len()
        )));
    }
    let mut names = HashSet::new();
    let mut parsed = Vec::with_capacity(volumes.len());
    for volume in volumes {
        let label = !volume.name.is_empty()
            && volume.name.len() <= 63
            && volume
                .name
                .bytes()
                .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || b == b'-');
        if !label {
            return Err(Error::Invalid(format!(
                "volume name {:?} is not 1 to 63 bytes of lower-case letters, digits and '-'",
                volume.name
            )));
        }
        if !names.insert(volume.name.clone()) {
            return Err(Error::Invalid(format!(
                "volume {:?} is listed twice",
                volume.name
            )));
        }
        let medium = match volume.medium() {
            proto::VolumeMedium::Disk => Medium::Disk,
            proto::VolumeMedium::Memory => Medium::Memory,
            proto::VolumeMedium::Image => Medium::Image(Uuid::parse(&volume.image_uuid)?),
            proto::VolumeMedium::Claim => Medium::Claim {
                disk: Uuid::parse(&volume.disk_uuid)?,
                fs_group: volume.fs_group,
            },
            proto::VolumeMedium::Unspecified => {
                return Err(Error::Invalid(format!(
                    "volume {:?} has no medium",
                    volume.name
                )));
            }
        };
        parsed.push(VolumeSpec {
            name: volume.name,
            medium,
            size_bytes: volume.size_bytes,
        });
    }
    Ok(parsed)
}

/// What an exec starts from where its request names nothing: the environment under its own, the
/// working directory and the user of the entrypoint or of a container's process.
pub(crate) struct Defaults {
    pub(crate) env: HashMap<String, String>,
    pub(crate) working_dir: String,
    pub(crate) user: Option<UserSpec>,
    pub(crate) additional_gids: Vec<u32>,
}

/// What the containers are made and run with: the kernel side of the Pod and the guest's own.
#[derive(Clone)]
pub(crate) struct Host {
    pub(crate) pod: Arc<dyn Pod>,
    pub(crate) layers: Arc<dyn Layers>,
    /// The guest's own exec table, whose bounds each container's takes.
    pub(crate) execs: Arc<Execs>,
    pub(crate) console: Arc<dyn Console>,
    /// The network the Pod booted with, whose loopback the probes connect to.
    pub(crate) network: NetworkConfig,
    /// The Pod's volumes.
    pub(crate) volumes: Arc<[VolumeSpec]>,
}

/// The read-only layers the containers use, images and plugins' alike, each mounted once and
/// detached with the last container that uses it.
#[derive(Default)]
struct Counted {
    users: Mutex<HashMap<Uuid, (PathBuf, usize)>>,
}

impl Counted {
    fn mount(&self, layers: &dyn Layers, uuid: &Uuid) -> io::Result<PathBuf> {
        let mut users = lock(&self.users);
        if let Some((dir, count)) = users.get_mut(uuid) {
            *count += 1;
            return Ok(dir.clone());
        }
        let dir = layers.mount(uuid)?;
        users.insert(*uuid, (dir.clone(), 1));
        Ok(dir)
    }

    fn unmount(&self, layers: &dyn Layers, uuid: &Uuid) -> io::Result<()> {
        let mut users = lock(&self.users);
        match users.get_mut(uuid) {
            Some((_, count)) if *count > 1 => {
                *count -= 1;
                Ok(())
            }
            Some(_) => {
                users.remove(uuid);
                layers.unmount(uuid)
            }
            None => Ok(()),
        }
    }
}

/// The layers as one container's plugins see them: shared mounts, and the container's trees.
struct Within {
    layers: Arc<dyn Layers>,
    counted: Arc<Counted>,
    sandbox: Arc<dyn Sandbox>,
    /// Where the container's image is mounted.
    image: PathBuf,
}

impl Layers for Within {
    fn mount(&self, uuid: &Uuid) -> io::Result<PathBuf> {
        self.counted.mount(self.layers.as_ref(), uuid)
    }

    fn unmount(&self, uuid: &Uuid) -> io::Result<()> {
        self.counted.unmount(self.layers.as_ref(), uuid)
    }

    fn image_os_release(&self) -> io::Result<String> {
        fs::read_to_string(self.image.join("etc/os-release"))
            .or_else(|_| fs::read_to_string(self.image.join("usr/lib/os-release")))
    }

    fn read(&self, layer: &Path, relative: &str) -> io::Result<Option<String>> {
        self.layers.read(layer, relative)
    }

    fn merge(&self, tree: &str, lowers: &[PathBuf]) -> io::Result<()> {
        self.sandbox.merge(tree, lowers)
    }
}

/// One container.
struct Container {
    spec: ContainerSpec,
    sandbox: Arc<dyn Sandbox>,
    execs: Arc<Execs>,
    /// Where its image is mounted.
    image: PathBuf,
    /// The uid and gid its process runs as, once started.
    ids: Mutex<Option<(u32, u32)>>,
    /// Held while a start or a stop runs, so they take turns.
    turn: tokio::sync::Mutex<()>,
    /// Its probes, from its process's start.
    probes: OnceLock<Arc<Probes>>,
    /// The plugins merged over its trees. Held while a change runs.
    plugins: Arc<tokio::sync::Mutex<Applied>>,
}

impl Container {
    fn record(&self) -> proto::Container {
        let process = self.execs.record(ENTRYPOINT);
        let state = match &process {
            None => ContainerState::Created,
            Some(record) if record.status() == ExecStatus::Started => ContainerState::Running,
            Some(_) => ContainerState::Exited,
        };
        proto::Container {
            name: self.spec.name.clone(),
            kubernetes_name: self.spec.kubernetes_name.clone(),
            image_digest: self.spec.image_digest.clone(),
            state: state.into(),
            process,
            user: lock(&self.ids).map(|(uid, gid)| Ids { uid, gid }),
        }
    }

    fn running(&self) -> bool {
        self.execs.running(ENTRYPOINT)
    }

    fn plugin_context(&self, host: &Host, counted: &Arc<Counted>) -> plugins::Context {
        plugins::Context {
            layers: Arc::new(Within {
                layers: host.layers.clone(),
                counted: counted.clone(),
                sandbox: self.sandbox.clone(),
                image: self.image.clone(),
            }),
            console: host.console.clone(),
            execs: self.execs.clone(),
            env: self.spec.env.clone(),
            working_dir: self.spec.working_dir.clone(),
            architecture: plugins::guest_architecture().to_owned(),
        }
    }
}

/// The containers of a Pod-form guest, by name.
#[derive(Default)]
pub(crate) struct Containers {
    table: Mutex<HashMap<String, Arc<Container>>>,
    counted: Arc<Counted>,
    /// Held while a create or a delete runs, so they take turns.
    changes: tokio::sync::Mutex<()>,
}

/// Run a blocking call off the async threads, naming it if it fails.
async fn blocking<T: Send + 'static>(
    context: &str,
    work: impl FnOnce() -> io::Result<T> + Send + 'static,
) -> Result<T, Error> {
    let failed = |source| Error::Io {
        context: context.to_owned(),
        source,
    };
    tokio::task::spawn_blocking(work)
        .await
        .map_err(|joined| failed(io::Error::other(joined)))?
        .map_err(failed)
}

impl Containers {
    fn find(&self, name: &str) -> Option<Arc<Container>> {
        lock(&self.table).get(name).cloned()
    }

    fn get(&self, name: &str) -> Result<Arc<Container>, Error> {
        self.find(name)
            .ok_or_else(|| Error::NotFound(format!("container {name}")))
    }

    /// The exec tables of every container, for the reaping of orphans.
    pub(crate) fn tables(&self) -> Vec<Arc<Execs>> {
        lock(&self.table)
            .values()
            .map(|container| container.execs.clone())
            .collect()
    }

    /// The exec table of the container `name`.
    pub(crate) fn execs(&self, name: &str) -> Result<Arc<Execs>, Error> {
        Ok(self.get(name)?.execs.clone())
    }

    /// The root the file calls on the container `name` resolve beneath.
    pub(crate) fn root(&self, name: &str) -> Result<PathBuf, Error> {
        Ok(self.get(name)?.sandbox.root().to_owned())
    }

    /// Give the root of every container the guest's new machine ID.
    pub(crate) async fn take_machine_id(&self, machine_id: String) -> Result<(), Error> {
        let _turn = self.changes.lock().await;
        let sandboxes: Vec<_> = lock(&self.table)
            .iter()
            .map(|(name, container)| (name.clone(), container.sandbox.clone()))
            .collect();
        for (name, sandbox) in sandboxes {
            let machine_id = machine_id.clone();
            blocking(
                &format!("write the machine ID on the disk of container {name}"),
                move || take_machine_id(sandbox.root(), &machine_id),
            )
            .await?;
        }
        Ok(())
    }

    /// What an exec in the container `name` starts from.
    pub(crate) fn defaults(&self, name: &str) -> Result<Defaults, Error> {
        let container = self.get(name)?;
        let spec = &container.spec;
        Ok(Defaults {
            env: spec.env.clone(),
            working_dir: spec.working_dir.clone(),
            user: spec.user.clone(),
            additional_gids: spec.additional_gids.clone(),
        })
    }

    /// The probes of the container `name`, once its process has started.
    pub(crate) fn probes(&self, name: &str) -> Result<Arc<Probes>, Error> {
        self.get(name)?
            .probes
            .get()
            .cloned()
            .ok_or_else(|| Error::PreconditionFailed(format!("container {name} has not started")))
    }

    /// Create the container `spec` describes, or answer the one made by an earlier call with it.
    pub(crate) async fn create(
        &self,
        host: &Host,
        spec: ContainerSpec,
    ) -> Result<proto::Container, Error> {
        let _turn = self.changes.lock().await;
        if let Some(known) = self.find(&spec.name) {
            return if known.spec == spec {
                Ok(known.record())
            } else {
                Err(Error::PreconditionFailed(format!(
                    "container {} exists with another description",
                    spec.name
                )))
            };
        }
        let (counted, layers, pod) = (self.counted.clone(), host.layers.clone(), host.pod.clone());
        let made = spec.clone();
        let (image, sandbox) = blocking("create the container", move || {
            let image = counted.mount(layers.as_ref(), &made.image)?;
            match pod.create(&made, &image) {
                Ok(sandbox) => Ok((image, sandbox)),
                Err(error) => {
                    // The image stays mounted when it does not detach; nothing uses it.
                    let _ = counted.unmount(layers.as_ref(), &made.image);
                    Err(error)
                }
            }
        })
        .await?;
        let container = Arc::new(Container {
            execs: Arc::new(host.execs.within(sandbox.clone())),
            spec,
            sandbox,
            image,
            ids: Mutex::new(None),
            turn: tokio::sync::Mutex::new(()),
            probes: OnceLock::new(),
            plugins: Arc::default(),
        });
        let record = container.record();
        lock(&self.table).insert(container.spec.name.clone(), container);
        Ok(record)
    }

    /// Start the container's process, or answer the container as it is when it has started.
    pub(crate) async fn start(&self, host: &Host, name: &str) -> Result<proto::Container, Error> {
        let container = self.get(name)?;
        let _turn = container.turn.lock().await;
        if container.execs.record(ENTRYPOINT).is_some() {
            return Ok(container.record());
        }
        let spec = &container.spec;
        let identity = match spec.user.clone() {
            Some(user) => Some(exec::resolve(container.execs.clone(), user).await?),
            None => None,
        };
        let identity = with_groups(identity, &spec.additional_gids);
        let record = container.execs.start(
            ExecRequest {
                exec_id: ENTRYPOINT.into(),
                argv: spec.argv.clone(),
                env: spec.env.clone(),
                working_dir: spec.working_dir.clone(),
                user: String::new(),
                stdin: spec.stdin,
                timeout_seconds: 0,
                terminal: spec.terminal,
                container: String::new(),
                hold_output: false,
                process_group: false,
                additional_gids: Vec::new(),
            },
            identity.as_ref(),
        )?;
        *lock(&container.ids) = Some(
            identity
                .as_ref()
                .map_or((0, 0), |identity| (identity.uid, identity.gid)),
        );
        if record.status() != ExecStatus::NotStarted {
            let probes = probes::start(
                spec.probes.clone(),
                probes::Context {
                    host: probes::loopback(&host.network),
                    execs: container.execs.clone(),
                    env: spec.env.clone(),
                    working_dir: spec.working_dir.clone(),
                    identity,
                },
            );
            // The turn is held and the process had no record, so the cell is empty.
            let _ = container.probes.set(probes);
        }
        Ok(container.record())
    }

    /// Send the container's process `signal`, give it `grace` to end, then kill its cgroup, so
    /// that nothing it started outlives it in a PID namespace the Pod shares, and answer it once
    /// it has ended. One not running is answered as it is, its cgroup killed for SIGKILL.
    pub(crate) async fn stop(
        &self,
        name: &str,
        signal: Signal,
        grace: Duration,
    ) -> Result<proto::Container, Error> {
        let container = self.get(name)?;
        let _turn = container.turn.lock().await;
        let kill = || {
            let sandbox = container.sandbox.clone();
            blocking("kill the container", move || sandbox.kill())
        };
        if !container.running() {
            if signal == Signal::SIGKILL {
                kill().await?;
            }
            return Ok(container.record());
        }
        // The process may end before the signal reaches it; its record says how it ended.
        let _ = container.execs.signal(ENTRYPOINT, signal as i32);
        if !grace.is_zero() {
            // Whether it ended in time or not, the cgroup is killed next.
            let _ = tokio::time::timeout(grace, container.execs.wait(ENTRYPOINT)).await;
        }
        kill().await?;
        container.execs.wait(ENTRYPOINT).await?;
        Ok(container.record())
    }

    /// Delete a container that is not running, with its root, writable layer and cgroup, and
    /// detach its image when no other container uses it. A name not held succeeds.
    pub(crate) async fn delete(&self, host: &Host, name: &str) -> Result<(), Error> {
        let _turn = self.changes.lock().await;
        let Some(container) = self.find(name) else {
            // A guest that booted again holds no container, and the root disk still has its layer.
            check_name(name)?;
            let (pod, name) = (host.pod.clone(), name.to_owned());
            return blocking("remove the writable layer", move || pod.remove_layer(&name)).await;
        };
        if container.running() {
            return Err(Error::PreconditionFailed(format!(
                "container {name} is running"
            )));
        }
        container
            .plugins
            .lock()
            .await
            .release(&container.plugin_context(host, &self.counted))
            .await;
        let (sandbox, counted, layers) = (
            container.sandbox.clone(),
            self.counted.clone(),
            host.layers.clone(),
        );
        let image = container.spec.image;
        blocking("delete the container", move || {
            sandbox.delete()?;
            counted.unmount(layers.as_ref(), &image)
        })
        .await?;
        lock(&self.table).remove(name);
        Ok(())
    }

    /// Make `wanted` the plugins merged over the container's trees, its services running in it.
    pub(crate) async fn apply_plugins(
        &self,
        host: &Host,
        name: &str,
        wanted: Vec<Plugin>,
    ) -> Result<Vec<RunningService>, Error> {
        let container = self.get(name)?;
        let context = container.plugin_context(host, &self.counted);
        plugins::apply(&container.plugins, context, wanted).await
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn request() -> proto::CreateContainerRequest {
        proto::CreateContainerRequest {
            name: "app".into(),
            image_uuid: "0f1e2d3c-4b5a-6978-8796-a5b4c3d2e1f0".into(),
            command: vec!["/bin/app".into()],
            args: vec!["--serve".into()],
            ..Default::default()
        }
    }

    fn volumes() -> Vec<VolumeSpec> {
        vec![VolumeSpec {
            name: "cache".into(),
            medium: Medium::Disk,
            size_bytes: 0,
        }]
    }

    #[test]
    fn the_command_line_is_the_command_then_the_args() {
        let spec = ContainerSpec::parse(request(), &volumes()).unwrap();
        assert_eq!(spec.argv, ["/bin/app", "--serve"]);
    }

    #[test]
    fn a_mount_of_a_volume_the_pod_lacks_is_refused() {
        let mount = |volume: &str| proto::VolumeMount {
            volume: volume.into(),
            path: "/cache".into(),
            ..Default::default()
        };
        let with = |volume: &str| proto::CreateContainerRequest {
            mounts: vec![mount(volume)],
            ..request()
        };
        assert!(ContainerSpec::parse(with("cache"), &volumes()).is_ok());
        assert!(matches!(
            ContainerSpec::parse(with("other"), &volumes()),
            Err(Error::Invalid(_))
        ));
    }

    #[test]
    fn a_sub_path_that_leaves_the_volume_is_refused() {
        let with = |sub_path: &str| proto::CreateContainerRequest {
            mounts: vec![proto::VolumeMount {
                volume: "cache".into(),
                path: "/cache".into(),
                sub_path: sub_path.into(),
                read_only: false,
            }],
            ..request()
        };
        assert!(ContainerSpec::parse(with("a/b"), &volumes()).is_ok());
        for bad in ["../a", "/a", "a/../b", "a//b"] {
            assert!(
                matches!(
                    ContainerSpec::parse(with(bad), &volumes()),
                    Err(Error::Invalid(_))
                ),
                "{bad}"
            );
        }
    }

    #[test]
    fn capabilities_are_named_with_or_without_the_prefix() {
        let with = |names: &[&str]| proto::CreateContainerRequest {
            capabilities: Some(proto::Capabilities {
                names: names.iter().map(|name| (*name).to_owned()).collect(),
            }),
            ..request()
        };
        let spec =
            ContainerSpec::parse(with(&["CAP_NET_BIND_SERVICE", "chown"]), &volumes()).unwrap();
        assert_eq!(spec.capabilities, vec![10, 0]);
        assert!(matches!(
            ContainerSpec::parse(with(&["CAP_FLY"]), &volumes()),
            Err(Error::Invalid(_))
        ));
        // An unset field keeps containerd's default set, never every capability.
        let default = ContainerSpec::parse(request(), &volumes())
            .unwrap()
            .capabilities;
        assert_eq!(default.len(), DEFAULT_CAPABILITIES.len());
        assert!(default.contains(&27), "MKNOD is in the default set");
        assert!(!default.contains(&21), "SYS_ADMIN is not");
        // An empty list keeps none.
        assert!(
            ContainerSpec::parse(with(&[]), &volumes())
                .unwrap()
                .capabilities
                .is_empty()
        );
    }

    #[test]
    fn a_name_that_cannot_name_a_directory_is_refused() {
        for bad in ["", ".hidden", "a/b", &"x".repeat(129)] {
            let named = proto::CreateContainerRequest {
                name: bad.to_owned(),
                ..request()
            };
            assert!(
                matches!(
                    ContainerSpec::parse(named, &volumes()),
                    Err(Error::Invalid(_))
                ),
                "{bad:?}"
            );
        }
    }

    #[test]
    fn volumes_need_a_label_a_medium_and_a_unique_name() {
        let volume = |name: &str, medium: proto::VolumeMedium| proto::Volume {
            name: name.into(),
            medium: medium.into(),
            size_bytes: 0,
            ..proto::Volume::default()
        };
        let disk = proto::VolumeMedium::Disk;
        assert!(parse_volumes(vec![volume("a", disk), volume("b-1", disk)]).is_ok());
        let image = |uuid: &str| proto::Volume {
            image_uuid: uuid.into(),
            ..volume("tools", proto::VolumeMedium::Image)
        };
        assert_eq!(
            parse_volumes(vec![image("0f1e2d3c-4b5a-6978-8796-a5b4c3d2e1f0")])
                .unwrap()
                .first()
                .map(|volume| volume.medium),
            Some(Medium::Image(
                Uuid::parse("0f1e2d3c-4b5a-6978-8796-a5b4c3d2e1f0").unwrap()
            ))
        );
        let claim = |uuid: &str| proto::Volume {
            disk_uuid: uuid.into(),
            fs_group: 2000,
            ..volume("data", proto::VolumeMedium::Claim)
        };
        assert_eq!(
            parse_volumes(vec![claim("0f1e2d3c-4b5a-6978-8796-a5b4c3d2e1f0")])
                .unwrap()
                .first()
                .map(|volume| volume.medium),
            Some(Medium::Claim {
                disk: Uuid::parse("0f1e2d3c-4b5a-6978-8796-a5b4c3d2e1f0").unwrap(),
                fs_group: 2000,
            })
        );
        for nameless in [image(""), claim("")] {
            assert!(matches!(
                parse_volumes(vec![nameless]),
                Err(Error::Invalid(_))
            ));
        }
        for bad in [
            vec![volume("A", disk)],
            vec![volume("a", proto::VolumeMedium::Unspecified)],
            vec![volume("a", disk), volume("a", disk)],
        ] {
            assert!(matches!(parse_volumes(bad), Err(Error::Invalid(_))));
        }
    }
}
