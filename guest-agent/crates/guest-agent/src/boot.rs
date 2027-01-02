//! The boot: what micad's description sets going, in the order `guest.md` gives, and the state
//! the rest of the service reads to know whether the guest is ready.

use std::io;
use std::sync::{Arc, OnceLock};

use tokio::sync::watch;

use crate::claims::{Claims, THAW_AFTER};
use crate::containers::{Containers, Host};
use crate::description::{
    BootDescription, CatchUp, Description, NetworkConfig, PodDescription, RunConfig,
};
use crate::error::{BootStep, Error, Unbooted};
use crate::exec::Execs;
use crate::plugins::{self, Applied, Plugin};
use crate::probes::{self, Probes};
use crate::system::{Disks, Pod, Resources, SharedMemory, System};
use crate::uuid::Filesystem;
use crate::v1alpha1::{ExecRequest, ExecStatus, RunningService};

/// The exec ID the entrypoint runs under.
pub const ENTRYPOINT: &str = "entrypoint";

/// A boot step that failed.
#[derive(Debug, Clone)]
pub(crate) struct Failure {
    pub(crate) step: BootStep,
    pub(crate) detail: String,
}

impl Failure {
    fn new(step: BootStep, cause: impl std::fmt::Display) -> Self {
        Self {
            step,
            detail: cause.to_string(),
        }
    }

    /// The line the console carries for it.
    pub(crate) fn console_line(&self) -> String {
        format!(
            "mica-guest-agent: boot failed step={} detail={}",
            self.step, self.detail
        )
    }
}

impl From<Failure> for Error {
    fn from(failure: Failure) -> Self {
        Self::Boot {
            step: failure.step,
            detail: failure.detail,
        }
    }
}

/// Where the boot stands.
#[derive(Debug, Clone)]
enum Phase {
    /// The agent does not boot the guest: it only serves.
    Disabled,
    /// Waiting for micad's description.
    Pending,
    /// A description arrived and its steps are running.
    Booting,
    /// Every step succeeded, and the entrypoint runs as the uid and gid it holds; a Pod-form
    /// guest runs none and holds 0:0.
    Booted(Arc<Description>, (u32, u32)),
    /// A step failed; the guest stays as that step left it.
    Failed(Failure),
}

/// The boot of one guest.
pub(crate) struct Boot {
    phase: watch::Sender<Phase>,
    /// What the steps act on; `None` when the agent does not boot the guest.
    system: Option<System>,
    execs: Arc<Execs>,
    /// The restore ID of the last catch-up that succeeded. It is held while a catch-up runs, so
    /// two calls with one ID do the work once.
    last_restore: tokio::sync::Mutex<Option<String>>,
    claims: Arc<Claims>,
    /// The workload's probes, set by the boot step that starts the entrypoint.
    probes: OnceLock<Arc<Probes>>,
    /// The plugins merged now. It is held while a change runs, so changes take turns.
    plugins: Arc<tokio::sync::Mutex<Applied>>,
    /// The containers of a Pod-form guest.
    containers: Containers,
}

impl Boot {
    /// A boot waiting for micad's description.
    pub(crate) fn pending(system: System, execs: Arc<Execs>) -> Self {
        Self {
            phase: watch::Sender::new(Phase::Pending),
            system: Some(system),
            execs,
            last_restore: tokio::sync::Mutex::new(None),
            claims: Arc::default(),
            probes: OnceLock::new(),
            plugins: Arc::default(),
            containers: Containers::default(),
        }
    }

    /// No boot: the agent serves from the start and refuses to be described.
    pub(crate) fn disabled(execs: Arc<Execs>) -> Self {
        Self {
            phase: watch::Sender::new(Phase::Disabled),
            system: None,
            execs,
            last_restore: tokio::sync::Mutex::new(None),
            claims: Arc::default(),
            probes: OnceLock::new(),
            plugins: Arc::default(),
            containers: Containers::default(),
        }
    }

    /// The probes of the booted guest. An agent that does not boot the guest runs none.
    pub(crate) fn probes(&self) -> Result<Arc<Probes>, Error> {
        self.ready()?;
        self.probes.get().cloned().ok_or_else(|| {
            Error::PreconditionFailed(
                "this agent does not boot the guest and runs no probes".into(),
            )
        })
    }

    /// The entrypoint's run configuration, which an exec starts from, or `None` for an agent that
    /// does not boot the guest. Called after `ready`, so a guest still booting has none.
    pub(crate) fn run_config(&self) -> Option<RunConfig> {
        match &*self.phase.borrow() {
            Phase::Booted(description, _) => match description.as_ref() {
                Description::Image(image) => Some(image.run.clone()),
                Description::Pod(_) => None,
            },
            _ => None,
        }
    }

    /// The containers of the guest.
    pub(crate) fn containers(&self) -> &Containers {
        &self.containers
    }

    /// What the containers are made and run with, once a Pod-form guest has booted; `None` for
    /// any other guest. Called after `ready`.
    pub(crate) fn pod(&self) -> Option<Host> {
        let system = self.system.as_ref()?;
        match &*self.phase.borrow() {
            Phase::Booted(description, _) => match description.as_ref() {
                Description::Pod(pod) => Some(Host {
                    pod: system.pod.clone(),
                    layers: system.layers.clone(),
                    execs: self.execs.clone(),
                    console: system.console.clone(),
                    network: pod.network.clone(),
                    volumes: pod.volumes.clone().into(),
                }),
                Description::Image(_) => None,
            },
            _ => None,
        }
    }

    /// Whether the calls that act on the guest may be served.
    pub(crate) fn ready(&self) -> Result<(), Error> {
        match &*self.phase.borrow() {
            Phase::Disabled | Phase::Booted(..) => Ok(()),
            Phase::Pending | Phase::Booting => Err(Error::NotBooted {
                state: Unbooted::Pending,
                reason: "the guest has not booted: Boot has not succeeded".into(),
            }),
            Phase::Failed(Failure { step, detail }) => Err(Error::NotBooted {
                state: Unbooted::Failed,
                reason: format!("the guest did not boot: boot step {step}: {detail}"),
            }),
        }
    }

    /// The disks of this guest, or why there are none: the agent that only serves the channel is
    /// not a guest, and its `/sys` is not one's.
    pub(crate) fn disks(&self) -> Result<Arc<dyn Disks>, Error> {
        self.system
            .as_ref()
            .map(|system| system.disks.clone())
            .ok_or_else(|| {
                Error::PreconditionFailed(
                    "this agent is not the guest's init and has no disks".into(),
                )
            })
    }

    /// The memory this guest shares with the host, or why there is none, for the reason `disks`
    /// gives.
    pub(crate) fn shared_memory(&self) -> Result<Arc<dyn SharedMemory>, Error> {
        self.system
            .as_ref()
            .map(|system| system.shared_memory.clone())
            .ok_or_else(|| {
                Error::PreconditionFailed(
                    "this agent is not the guest's init and has no shared memory".into(),
                )
            })
    }

    /// The resources of this guest, or why there are none, for the reason `disks` gives.
    pub(crate) fn resources(&self) -> Result<Arc<dyn Resources>, Error> {
        self.system
            .as_ref()
            .map(|system| system.resources.clone())
            .ok_or_else(|| {
                Error::PreconditionFailed(
                    "this agent is not the guest's init and has no vCPUs to bring online".into(),
                )
            })
    }

    /// The refusal of a call that needs a booted guest, or `None` when the guest has booted.
    fn unbooted(&self, reason: &str) -> Option<Error> {
        let state = match &*self.phase.borrow() {
            Phase::Booted(..) => return None,
            Phase::Failed(_) => Unbooted::Failed,
            Phase::Disabled | Phase::Pending | Phase::Booting => Unbooted::Pending,
        };
        Some(Error::NotBooted {
            state,
            reason: reason.into(),
        })
    }

    /// Resolves once every step has succeeded; never, if one fails.
    pub(crate) async fn booted(&self) {
        let mut phase = self.phase.subscribe();
        // The sender lives as long as `self`, so the wait ends only on success.
        let _ = phase
            .wait_for(|phase| matches!(phase, Phase::Booted(..)))
            .await;
    }

    /// Start the boot for `description`, or find what an earlier call to it came to, and wait
    /// for it to settle. A boot that starts sets the clock to `host_unix_nanos` first; a repeat
    /// carries a time that is ignored. It returns the uid and gid the entrypoint runs as, 0:0 for
    /// a description with no user.
    ///
    /// The steps run in a task of their own, which settles the phase whatever becomes of this
    /// call: a client that gives up, or a connection that resets, leaves the boot running and a
    /// repeat finds its outcome.
    pub(crate) async fn boot(
        self: &Arc<Self>,
        description: Description,
        host_unix_nanos: Option<i64>,
    ) -> Result<(u32, u32), Error> {
        let Some(system) = self.system.clone() else {
            return Err(Error::PreconditionFailed(
                "this agent does not boot the guest".into(),
            ));
        };
        let claimed = self.phase.send_if_modified(|phase| {
            let pending = matches!(phase, Phase::Pending);
            if pending {
                *phase = Phase::Booting;
            }
            pending
        });
        if claimed {
            let boot = self.clone();
            let description = description.clone();
            tokio::spawn(async move {
                let settled = match boot.steps(&system, &description, host_unix_nanos).await {
                    Ok(ids) => Phase::Booted(Arc::new(description), ids),
                    Err(failure) => {
                        system.console.line(&failure.console_line());
                        Phase::Failed(failure)
                    }
                };
                boot.phase.send_replace(settled);
            });
        }
        let settled = self
            .phase
            .subscribe()
            .wait_for(|phase| !matches!(phase, Phase::Booting))
            .await
            .map(|phase| phase.clone())
            .map_err(|_| Error::PreconditionFailed("the boot was dropped".into()))?;
        match settled {
            Phase::Booted(done, ids) if *done == description => Ok(ids),
            Phase::Booted(..) => Err(Error::PreconditionFailed(
                "the guest booted with a different description".into(),
            )),
            Phase::Failed(failure) => Err(failure.into()),
            Phase::Disabled | Phase::Pending | Phase::Booting => {
                Err(Error::PreconditionFailed("the boot did not settle".into()))
            }
        }
    }

    /// Replace the Machine's network configuration, once the guest has booted.
    pub(crate) async fn update_network(&self, config: NetworkConfig) -> Result<(), Error> {
        let Some(system) = &self.system else {
            return Err(Error::PreconditionFailed(
                "this agent does not boot the guest".into(),
            ));
        };
        if let Some(refusal) =
            self.unbooted("the network is configured by Boot, which has not succeeded")
        {
            return Err(refusal);
        }
        let network = system.network.clone();
        let applied = config.clone();
        blocking(BootStep::Network, move || network.apply(&applied)).await?;
        self.write_hosts(config).await
    }

    /// Has the names of a Pod-form guest's containers follow its network and its hostname.
    async fn write_hosts(&self, network: NetworkConfig) -> Result<(), Error> {
        match self.pod() {
            Some(host) => io_step("write /etc/hosts", move || host.pod.write_hosts(&network)).await,
            None => Ok(()),
        }
    }

    /// Make `wanted` the plugins merged over the booted root, once the guest has booted, and
    /// answer the services that run for them.
    pub(crate) async fn apply_plugins(
        &self,
        wanted: Vec<Plugin>,
    ) -> Result<Vec<RunningService>, Error> {
        let Some(system) = &self.system else {
            return Err(Error::PreconditionFailed(
                "this agent does not boot the guest".into(),
            ));
        };
        if let Some(refusal) =
            self.unbooted("plugins are merged into a booted root, and Boot has not succeeded")
        {
            return Err(refusal);
        }
        if self.pod().is_some() {
            return Err(Error::PreconditionFailed(
                "a Pod-form guest merges plugins into a container, and none is named".into(),
            ));
        }
        let run = self.run_config();
        let context = plugins::Context {
            layers: system.layers.clone(),
            console: system.console.clone(),
            execs: self.execs.clone(),
            env: run.as_ref().map(|run| run.env.clone()).unwrap_or_default(),
            working_dir: run.map(|run| run.working_dir).unwrap_or_default(),
            architecture: plugins::guest_architecture().to_owned(),
        };
        plugins::apply(&self.plugins, context, wanted).await
    }

    /// Catch a restored guest up: entropy, then the clock, then a new identity when the restore
    /// gives one, then the network, whose addresses the containers' `/etc/hosts` has. A call with the
    /// restore ID of the last one that succeeded has nothing left to do.
    ///
    /// A call dropped part-way leaves the ID unrecorded, so a repeat does every step again,
    /// each of which is safe to do twice.
    pub(crate) async fn catch_up(&self, request: CatchUp) -> Result<(), Error> {
        let Some(system) = &self.system else {
            return Err(Error::PreconditionFailed(
                "this agent does not boot the guest".into(),
            ));
        };
        if let Some(refusal) = self.unbooted("the guest has not booted: Boot has not succeeded") {
            return Err(refusal);
        }
        let mut last = self.last_restore.lock().await;
        if last.as_deref() == Some(request.restore_id.as_str()) {
            return Ok(());
        }
        // The snapshot was taken of a guest whose claims were frozen.
        self.thaw_claims().await?;
        let entropy = system.entropy.clone();
        let bytes = request.entropy;
        io_step("mix entropy into the kernel's pool", move || {
            entropy.mix_and_reseed(&bytes)
        })
        .await?;
        let clock = system.clock.clone();
        let nanos = request.host_unix_nanos;
        io_step("set the wall clock", move || clock.set_realtime(nanos)).await?;
        if let Some(given) = request.identity {
            let identity = system.identity.clone();
            let machine_id = given.machine_id.clone();
            io_step("take the new identity", move || {
                identity.take(&given.hostname, &given.machine_id)
            })
            .await?;
            self.containers.take_machine_id(machine_id).await?;
        }
        let network = system.network.clone();
        let config = request.network.clone();
        io_step("configure the network", move || network.apply(&config)).await?;
        self.write_hosts(request.network).await?;
        *last = Some(request.restore_id);
        Ok(())
    }

    /// The Pod whose claim volumes a call acts on, or why there is none.
    fn claims_of(&self) -> Result<Arc<dyn Pod>, Error> {
        self.system
            .as_ref()
            .map(|system| system.pod.clone())
            .ok_or_else(|| {
                Error::PreconditionFailed(
                    "this agent is not the guest's init and has no claim volumes".into(),
                )
            })
    }

    /// Write the claim volumes out.
    pub(crate) async fn sync_claims(&self) -> Result<(), Error> {
        let (claims, pod) = (self.claims.clone(), self.claims_of()?);
        io_step("write the claim volumes out", move || claims.sync(&*pod)).await
    }

    /// Freeze the claim volumes for at most `THAW_AFTER`.
    pub(crate) async fn freeze_claims(&self) -> Result<(), Error> {
        let (claims, pod) = (self.claims.clone(), self.claims_of()?);
        io_step("freeze the claim volumes", move || {
            claims.freeze(pod, THAW_AFTER)
        })
        .await
    }

    /// Thaw the claim volumes.
    pub(crate) async fn thaw_claims(&self) -> Result<(), Error> {
        let (claims, pod) = (self.claims.clone(), self.claims_of()?);
        io_step("thaw the claim volumes", move || claims.thaw(&*pod)).await
    }

    /// The steps of the boot of either form, after the clock is set.
    async fn steps(
        &self,
        system: &System,
        description: &Description,
        host_unix_nanos: Option<i64>,
    ) -> Result<(u32, u32), Failure> {
        if let Some(nanos) = host_unix_nanos {
            let clock = system.clock.clone();
            blocking(BootStep::Clock, move || clock.set_realtime(nanos)).await?;
        }
        match description {
            Description::Image(image) => self.image_steps(system, image).await,
            Description::Pod(pod) => self.pod_steps(system, pod).await,
        }
    }

    /// The steps of a Pod-form boot (ADR 0193 item 3.1): the root disk alone, a root of the
    /// agent's own, the network, the disks and the volumes, and no entrypoint.
    async fn pod_steps(
        &self,
        system: &System,
        description: &PodDescription,
    ) -> Result<(u32, u32), Failure> {
        let mounts = system.mounts.clone();
        let root_disk = description.root_disk;
        let device = blocking(BootStep::Check, move || {
            mounts.find_device(Filesystem::Ext4, &root_disk)
        })
        .await?;
        let pod = system.pod.clone();
        blocking(BootStep::MountRootDisk, move || {
            pod.mount_root_disk(&device)
        })
        .await?;
        let pod = system.pod.clone();
        blocking(BootStep::SwitchRoot, move || pod.switch_root()).await?;

        let network = system.network.clone();
        let config = description.network.clone();
        blocking(BootStep::Network, move || network.apply(&config)).await?;

        let disks = system.disks.clone();
        let mounts = system.mounts.clone();
        let host_directory = description.host_directory.clone();
        blocking(BootStep::MountDisks, move || {
            disks.mount_recorded().map_err(io::Error::other)?;
            match host_directory {
                Some(share) => mounts.mount_host_directory(&share.tag, &share.mount_path),
                None => Ok(()),
            }
        })
        .await?;

        let pod = system.pod.clone();
        let (volumes, config) = (description.volumes.clone(), description.network.clone());
        let shared = description.share_process_namespace;
        blocking(BootStep::Volumes, move || {
            pod.prepare(&volumes, &config, shared)
        })
        .await?;
        Ok((0, 0))
    }

    /// The steps of an image-form boot, each reported by its own name when it fails.
    async fn image_steps(
        &self,
        system: &System,
        description: &BootDescription,
    ) -> Result<(u32, u32), Failure> {
        let mounts = system.mounts.clone();
        let (image, root_disk) = (description.image, description.root_disk);
        let (image_device, root_device) = blocking(BootStep::Check, move || {
            Ok((
                mounts.find_device(Filesystem::Erofs, &image)?,
                mounts.find_device(Filesystem::Ext4, &root_disk)?,
            ))
        })
        .await?;

        let mounts = system.mounts.clone();
        blocking(BootStep::MountImage, move || {
            mounts.mount_image(&image_device)
        })
        .await?;
        let mounts = system.mounts.clone();
        blocking(BootStep::MountRootDisk, move || {
            mounts.mount_root_disk(&root_device)
        })
        .await?;
        let mounts = system.mounts.clone();
        blocking(BootStep::Overlay, move || mounts.overlay()).await?;
        let mounts = system.mounts.clone();
        blocking(BootStep::SwitchRoot, move || mounts.switch_root()).await?;

        let network = system.network.clone();
        let config = description.network.clone();
        blocking(BootStep::Network, move || network.apply(&config)).await?;

        if !description.files.is_empty() {
            let mounts = system.mounts.clone();
            let files = description.files.clone();
            blocking(BootStep::PlaceFiles, move || mounts.place_files(&files)).await?;
        }

        let disks = system.disks.clone();
        let mounts = system.mounts.clone();
        let host_directory = description.host_directory.clone();
        blocking(BootStep::MountDisks, move || {
            disks.mount_recorded().map_err(io::Error::other)?;
            match host_directory {
                Some(share) => mounts.mount_host_directory(&share.tag, &share.mount_path),
                None => Ok(()),
            }
        })
        .await?;

        let run = &description.run;
        let identity = match run.user.clone() {
            Some(spec) => {
                let execs = self.execs.clone();
                let disks = system.disks.clone();
                Some(
                    blocking(BootStep::ApplyUser, move || {
                        let identity = execs.identity(&spec)?;
                        disks
                            .set_owner(identity.uid, identity.gid)
                            .map_err(io::Error::other)?;
                        Ok(identity)
                    })
                    .await?,
                )
            }
            None => None,
        };
        let record = self
            .execs
            .start(
                ExecRequest {
                    exec_id: ENTRYPOINT.into(),
                    argv: run.argv.clone(),
                    env: run.env.clone(),
                    working_dir: run.working_dir.clone(),
                    user: String::new(),
                    stdin: false,
                    timeout_seconds: 0,
                    terminal: None,
                    container: String::new(),
                    hold_output: false,
                    process_group: false,
                    additional_gids: Vec::new(),
                },
                identity.as_ref(),
            )
            .map_err(|failed| Failure::new(BootStep::Entrypoint, failed))?;
        if record.status() == ExecStatus::NotStarted {
            return Err(Failure::new(BootStep::Entrypoint, record.reason));
        }
        let ids = identity
            .as_ref()
            .map_or((0, 0), |identity| (identity.uid, identity.gid));
        let probes = probes::start(
            run.probes.clone(),
            probes::Context {
                host: probes::loopback(&description.network),
                execs: self.execs.clone(),
                env: run.env.clone(),
                working_dir: run.working_dir.clone(),
                identity,
            },
        );
        // Only the one boot that claimed the phase gets here, so the cell is empty.
        let _ = self.probes.set(probes);
        Ok(ids)
    }
}

/// Run a blocking step of a catch-up off the async threads, naming it if it fails.
async fn io_step(
    context: &str,
    work: impl FnOnce() -> io::Result<()> + Send + 'static,
) -> Result<(), Error> {
    let failed = |source| Error::Io {
        context: context.to_owned(),
        source,
    };
    tokio::task::spawn_blocking(work)
        .await
        .map_err(|joined| failed(io::Error::other(joined)))?
        .map_err(failed)
}

/// Run a blocking step off the async threads, naming it if it fails.
async fn blocking<T: Send + 'static>(
    step: BootStep,
    work: impl FnOnce() -> io::Result<T> + Send + 'static,
) -> Result<T, Failure> {
    tokio::task::spawn_blocking(work)
        .await
        .map_err(|joined| Failure::new(step, joined))?
        .map_err(|failed| Failure::new(step, failed))
}
