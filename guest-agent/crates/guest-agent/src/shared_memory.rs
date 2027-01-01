//! The memory the guest shares with the host: a virtio-pmem device the kernel offers as device DAX,
//! found by a PCI rescan and released by removing it from the PCI bus, as a disk is (ADR 0214). While
//! it is there it is `/dev/mica/memory`, in the guest and in each of its containers.

use std::fs::{self, File};
use std::io;
use std::os::unix::fs::{PermissionsExt, chown};
use std::path::PathBuf;
use std::sync::Mutex;
use std::thread::sleep;
use std::time::{Duration, Instant};

use nix::errno::Errno;

use crate::disks::pci_address;
use crate::system::{SharedMemory, SharedMemoryDevice};

/// How long a rescan or a removal is given to show in `/sys`.
const WAIT: Duration = Duration::from_secs(5);
/// How often the devices are listed while waiting. A computer's first picture after a wake waits for one.
const POLL: Duration = Duration::from_millis(5);

/// The directory below `/dev` that a container has the guest's of, and the name of the memory there.
/// The kernel's own name of a device may be another each time.
pub(crate) const DIRECTORY: &str = "mica";
const MEMORY: &str = "memory";

/// The group that opens the memory as root does, for a driver that is not root. The number is of
/// none that a distribution or systemd gives out.
const GROUP: u32 = 61101;

/// What a virtio device's `device` file reads for a virtio-pmem (`VIRTIO_ID_PMEM`).
const VIRTIO_PMEM: &str = "0x001b";

/// The shared memory of a Linux kernel, through `/sys` and `/dev`.
pub struct LinuxSharedMemory {
    sys: PathBuf,
    dev: PathBuf,
    group: u32,
    wait: Duration,
    /// Held for the whole of a call, so that a find does not take a device a release is removing.
    calls: Mutex<()>,
}

impl Default for LinuxSharedMemory {
    fn default() -> Self {
        Self::at("/sys", "/dev", GROUP, WAIT)
    }
}

impl LinuxSharedMemory {
    /// The shared memory found under `sys` and `dev` and given to `group`, each wait lasting up to
    /// `wait`.
    fn at(sys: impl Into<PathBuf>, dev: impl Into<PathBuf>, group: u32, wait: Duration) -> Self {
        Self {
            sys: sys.into(),
            dev: dev.into(),
            group,
            wait,
            calls: Mutex::default(),
        }
    }

    /// The names of the DAX devices.
    fn devices(&self) -> io::Result<Vec<String>> {
        fs::read_dir(self.sys.join("bus/dax/devices"))?
            .map(|entry| Ok(entry?.file_name().to_string_lossy().into_owned()))
            .collect()
    }

    /// The one DAX device, or `None` while there is none. A Machine is given one shared memory, so
    /// a second device is an error.
    fn device(&self) -> io::Result<Option<String>> {
        let mut names = self.devices()?;
        let name = names.pop();
        if names.is_empty() {
            Ok(name)
        } else {
            Err(io::Error::other("more than one shared memory device"))
        }
    }

    /// Whether the device of that name opens. The kernel makes the node a moment after the device, and
    /// it is a node of no device until the kernel has mapped the memory.
    fn opens(&self, name: &str) -> io::Result<bool> {
        match File::open(self.dev.join(name)) {
            Ok(_) => Ok(true),
            Err(error)
                if error.kind() == io::ErrorKind::NotFound
                    || error.raw_os_error() == Some(Errno::ENXIO as i32) =>
            {
                Ok(false)
            }
            Err(error) => Err(error),
        }
    }

    /// The device once it opens, or `None` when the wait is over.
    fn wait_for_device(&self) -> io::Result<Option<String>> {
        let start = Instant::now();
        loop {
            if let Some(name) = self.device()?
                && self.opens(&name)?
            {
                return Ok(Some(name));
            }
            if start.elapsed() >= self.wait {
                return Ok(None);
            }
            sleep(POLL);
        }
    }

    /// The PCI addresses of the virtio-pmem devices. One is here whether or not a driver took it
    /// and offers it as a DAX device.
    fn pmem_addresses(&self) -> io::Result<Vec<String>> {
        let mut found = Vec::new();
        for entry in fs::read_dir(self.sys.join("bus/virtio/devices"))? {
            let device = entry?.path();
            // A device unplugged since the listing has neither.
            let (Ok(kind), Ok(real)) = (
                fs::read_to_string(device.join("device")),
                fs::canonicalize(&device),
            ) else {
                continue;
            };
            if kind.trim() != VIRTIO_PMEM {
                continue;
            }
            let address = pci_address(&real).ok_or_else(|| {
                io::Error::other(format!("{} is on no PCI device", device.display()))
            })?;
            found.push(address);
        }
        Ok(found)
    }

    /// Give the device of that name to the group, and the memory's own name in place of one before it.
    fn place(&self, name: &str) -> io::Result<()> {
        let device = self.dev.join(name);
        chown(&device, None, Some(self.group))?;
        fs::set_permissions(&device, fs::Permissions::from_mode(0o660))?;
        let dir = self.dev.join(DIRECTORY);
        fs::create_dir_all(&dir)?;
        self.displace()?;
        fs::hard_link(device, dir.join(MEMORY))
    }

    fn displace(&self) -> io::Result<()> {
        match fs::remove_file(self.dev.join(DIRECTORY).join(MEMORY)) {
            Err(error) if error.kind() != io::ErrorKind::NotFound => Err(error),
            _ => Ok(()),
        }
    }

    fn lock(&self) -> io::Result<std::sync::MutexGuard<'_, ()>> {
        self.calls
            .lock()
            .map_err(|_| io::Error::other("an earlier call on the shared memory panicked"))
    }
}

impl SharedMemory for LinuxSharedMemory {
    fn find(&self) -> io::Result<SharedMemoryDevice> {
        let _calls = self.lock()?;
        fs::write(self.sys.join("bus/pci/rescan"), "1")?;
        let name = self
            .wait_for_device()?
            .ok_or_else(|| io::Error::other("no shared memory appeared after the rescan"))?;
        let size_bytes =
            fs::read_to_string(self.sys.join("bus/dax/devices").join(&name).join("size"))?
                .trim()
                .parse()
                .map_err(io::Error::other)?;
        self.place(&name)?;
        Ok(SharedMemoryDevice { name, size_bytes })
    }

    fn release(&self) -> io::Result<()> {
        let _calls = self.lock()?;
        self.displace()?;
        let mut addresses = self.pmem_addresses()?;
        let Some(address) = addresses.pop() else {
            return Ok(());
        };
        if !addresses.is_empty() {
            return Err(io::Error::other("more than one shared memory device"));
        }
        fs::write(
            self.sys
                .join("bus/pci/devices")
                .join(&address)
                .join("remove"),
            "1",
        )?;
        let start = Instant::now();
        while !self.pmem_addresses()?.is_empty() {
            if start.elapsed() >= self.wait {
                return Err(io::Error::other(
                    "the shared memory is still there after the removal",
                ));
            }
            sleep(POLL);
        }
        Ok(())
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::os::unix::fs::{MetadataExt, symlink};
    use std::os::unix::net::UnixListener;
    use std::path::Path;
    use std::thread::JoinHandle;

    /// More than a slow host takes; reached only when what is waited for never comes.
    const SLOW_HOST: Duration = Duration::from_secs(30);

    /// A fake `/sys` of a kernel with device DAX and no device.
    fn tree() -> io::Result<tempfile::TempDir> {
        let dir = tempfile::tempdir()?;
        fs::create_dir_all(dir.path().join("dev"))?;
        fs::create_dir_all(dir.path().join("bus/dax/devices"))?;
        fs::create_dir_all(dir.path().join("bus/pci/devices"))?;
        fs::create_dir_all(dir.path().join("bus/virtio/devices"))?;
        fs::write(dir.path().join("bus/pci/rescan"), "")?;
        Ok(dir)
    }

    /// The shared memory of such a kernel, for the group of who runs the test.
    fn memory(root: &Path, wait: Duration) -> LinuxSharedMemory {
        let group = nix::unistd::Gid::effective().as_raw();
        LinuxSharedMemory::at(root, root.join("dev"), group, wait)
    }

    /// A virtio device of the kind at a PCI address, as the kernel lays it out; gives its path.
    fn virtio(sys: &Path, name: &str, kind: &str, address: &str) -> io::Result<PathBuf> {
        let real = sys.join("devices/pci0000:00").join(address).join(name);
        fs::create_dir_all(&real)?;
        fs::write(real.join("device"), format!("{kind}\n"))?;
        let pci = sys.join("bus/pci/devices").join(address);
        fs::create_dir_all(&pci)?;
        fs::write(pci.join("remove"), "")?;
        symlink(&real, sys.join("bus/virtio/devices").join(name))?;
        Ok(real)
    }

    /// A DAX device over the virtio-pmem `virtio_name` at a PCI address.
    fn device(sys: &Path, name: &str, virtio_name: &str, address: &str) -> io::Result<()> {
        let real = virtio(sys, virtio_name, VIRTIO_PMEM, address)?
            .join("ndbus0/region0/dax0.0")
            .join(name);
        fs::create_dir_all(&real)?;
        fs::write(real.join("size"), "48234496\n")?;
        fs::write(sys.join("dev").join(name), name)?;
        symlink(&real, sys.join("bus/dax/devices").join(name))
    }

    /// Do `then` once a 1 is written to the file, as the kernel does for one of `/sys`.
    fn when_asked(
        file: PathBuf,
        then: impl FnOnce() -> io::Result<()> + Send + 'static,
    ) -> JoinHandle<io::Result<()>> {
        std::thread::spawn(move || {
            while fs::read_to_string(&file)? != "1" {
                sleep(Duration::from_millis(5));
            }
            then()
        })
    }

    #[test]
    fn find_takes_the_device_that_appears_after_the_rescan_and_a_repeat_finds_it_again()
    -> io::Result<()> {
        let dir = tree()?;
        let sys = dir.path().to_owned();
        let kernel = when_asked(sys.join("bus/pci/rescan"), move || {
            device(&sys, "dax0.0", "virtio4", "0000:00:06.0")
        });
        let memory = memory(dir.path(), SLOW_HOST);

        let found = memory.find()?;
        assert_eq!(
            (found.name.as_str(), found.size_bytes),
            ("dax0.0", 48_234_496)
        );
        assert_eq!(memory.find()?, found);
        let placed = dir.path().join("dev/mica/memory");
        assert_eq!(fs::read_to_string(&placed)?, "dax0.0");
        assert_eq!(placed.metadata()?.mode() & 0o7777, 0o660);
        kernel.join().unwrap()
    }

    #[test]
    fn find_waits_for_a_device_whose_node_does_not_open_yet() -> io::Result<()> {
        let dir = tree()?;
        device(dir.path(), "dax0.0", "virtio4", "0000:00:06.0")?;
        let node = dir.path().join("dev/dax0.0");
        fs::remove_file(&node)?;
        // Opening a socket fails as opening a node of no device does.
        let none = UnixListener::bind(&node)?;
        assert_eq!(
            File::open(&node).unwrap_err().raw_os_error(),
            Some(Errno::ENXIO as i32)
        );
        assert!(
            memory(dir.path(), Duration::from_millis(100))
                .find()
                .is_err()
        );

        let kernel = std::thread::spawn(move || {
            sleep(Duration::from_millis(120));
            fs::remove_file(&node)?;
            drop(none);
            fs::write(&node, "dax0.0")
        });
        memory(dir.path(), SLOW_HOST).find()?;
        kernel.join().unwrap()?;
        let placed = dir.path().join("dev/mica/memory");
        assert_eq!(fs::read_to_string(placed)?, "dax0.0");
        Ok(())
    }

    #[test]
    fn find_fails_with_no_device_with_two_and_on_a_kernel_without_device_dax() -> io::Result<()> {
        let dir = tree()?;
        let memory = memory(dir.path(), Duration::from_millis(100));

        assert!(memory.find().is_err());
        device(dir.path(), "dax0.0", "virtio4", "0000:00:06.0")?;
        device(dir.path(), "dax1.0", "virtio5", "0000:00:07.0")?;
        assert!(memory.find().is_err());
        assert!(memory.release().is_err());

        fs::remove_dir_all(dir.path().join("bus/dax"))?;
        assert!(memory.find().is_err());
        Ok(())
    }

    #[test]
    fn release_removes_the_pci_device_and_returns_when_the_memory_is_gone() -> io::Result<()> {
        let dir = tree()?;
        device(dir.path(), "dax0.0", "virtio4", "0000:00:06.0")?;
        virtio(dir.path(), "virtio1", "0x0002", "0000:00:03.0")?;
        let sys = dir.path().to_owned();
        let kernel = when_asked(
            dir.path().join("bus/pci/devices/0000:00:06.0/remove"),
            move || {
                sleep(Duration::from_millis(120));
                fs::remove_file(sys.join("bus/dax/devices/dax0.0"))?;
                fs::remove_file(sys.join("bus/virtio/devices/virtio4"))
            },
        );
        let memory = memory(dir.path(), SLOW_HOST);

        memory.release()?;
        assert!(memory.pmem_addresses()?.is_empty());
        memory.release()?;
        let disk = dir.path().join("bus/pci/devices/0000:00:03.0/remove");
        assert_eq!(fs::read_to_string(disk)?, "");
        kernel.join().unwrap()
    }

    #[test]
    fn release_removes_a_device_no_driver_offers_as_dax() -> io::Result<()> {
        let dir = tree()?;
        fs::remove_dir_all(dir.path().join("bus/dax"))?;
        virtio(dir.path(), "virtio4", VIRTIO_PMEM, "0000:00:06.0")?;
        let link = dir.path().join("bus/virtio/devices/virtio4");
        let kernel = when_asked(
            dir.path().join("bus/pci/devices/0000:00:06.0/remove"),
            move || fs::remove_file(link),
        );
        let memory = memory(dir.path(), SLOW_HOST);

        memory.release()?;
        memory.release()?;
        kernel.join().unwrap()
    }

    #[test]
    fn release_fails_while_the_kernel_keeps_the_device() -> io::Result<()> {
        let dir = tree()?;
        device(dir.path(), "dax0.0", "virtio4", "0000:00:06.0")?;
        let memory = memory(dir.path(), Duration::from_millis(100));

        assert!(memory.release().is_err());
        Ok(())
    }
}
