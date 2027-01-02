// Command entry is the entrypoint of the e2e's bootable image. Run without arguments it prints one
// line and stays running, so the Machine is Running while the test reads the line. Run as a command
// of an exec, or as arguments of the image's entrypoint, it does one short thing: "echo WORDS..."
// prints them, "exit N" ends with code N, "cat FILE" prints the file, "ls DIR" prints the names in
// the directory, one to a line, "put FILE WORDS..." writes them to the start of the file and syncs it,
// "head FILE N" prints its first N bytes, "noise N" prints N bytes that math/rand/v2's ChaCha8 makes
// of a seed of zeros, "now" prints the guest's wall clock in nanoseconds since the epoch, "console WORDS..." writes them to the guest's console, "dial HOST:PORT" opens a TCP
// connection and prints connected, refused or timeout, and "listen PORT..." accepts TCP connections
// on each port, prints "listening PORT" once each is bound, and stays running, "greet PORT..." and
// "greet-udp HOST:PORT..." greet whoever connects or sends a datagram, print "greeting" and what they
// were given once it is bound, and stay running, "ask HOST:PORT WORDS..." and "ask-udp HOST:PORT" print
// what the address answers over TCP and UDP, "serve PORT" answers
// HTTP on the port, 200 to GET /ok, 500 to GET /broken and 404 to any other path, prints "serving
// PORT" once it is bound, and stays running, "monitor PORT" is a driver of a monitor whose picture
// changes five times a second, on the vsock port, prints "monitor PORT" once it is bound, and stays running, "uname" prints the
// release and the version of the kernel the guest booted, one to a line, "shm" creates a System V
// shared memory segment, attaches it, writes and reads it back, removes it, and prints "shm ok",
// "random" prints 32 bytes of the kernel's random numbers in hex,
// "timers" prints how finely the kernel's timers fire, in nanoseconds,
// "map-dax FILE WORDS..." maps the first 2 MiB of a device DAX file, prints the line at its start and
// writes the words there in its place, and "ignore-term" ignores
// SIGTERM, prints "ignoring SIGTERM" once it does, and stays running, "probe NAME..." prints one line
// with the user and group the program runs as, its supplementary groups, and each named environment
// variable as NAME=value, and stays running, "stat FILE" prints the file's mode, owner and group, and
// "mount-check PATH" prints one line saying whether PATH is a mount, whether it holds an ext4
// filesystem and whether a file written there reads back, and stays running, as "mount-check-once
// PATH" does not, "disk-size PATH" prints the size of the filesystem under PATH and of the block
// device it is on, in bytes, "make-tree DIR" makes files, directories and links of several modes and
// owners under DIR and syncs none, "list-tree DIR" prints one line for each entry under DIR with its
// mode, owner, group and content, "fill FILE" writes the file until a write fails and prints how,
// "remove FILE" removes it, "pwd" prints the working directory the program runs in and stays
// running, and the programs "copy", "wait", "getenv", "cwd", "id", "append", "cut" and "mode" that the runtime API's
// conformance test runs, whose contract is its Config.ExecPrefix's.
package main

import (
	"bufio"
	crand "crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/rand/v2"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

func main() {
	if len(os.Args) > 1 {
		command(os.Args[1], os.Args[2:])
		return
	}
	fmt.Println("hello from the entrypoint")
	time.Sleep(time.Hour)
}

func command(name string, args []string) {
	switch name {
	case "echo":
		fmt.Println(strings.Join(args, " "))
	case "now":
		fmt.Println(time.Now().UnixNano())
	case "copy":
		if _, err := io.Copy(os.Stdout, os.Stdin); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
	case "wait":
		for {
			time.Sleep(time.Hour)
		}
	case "append":
		appendLine(args)
	case "append-wait":
		appendLine(args)
		for {
			time.Sleep(time.Hour)
		}
	case "getenv":
		value, ok := os.LookupEnv(args[0])
		if !ok {
			os.Exit(1)
		}
		fmt.Println(value)
	case "cwd":
		cwd, err := os.Getwd()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		fmt.Println(cwd)
	case "id":
		fmt.Printf("uid=%d gid=%d\n", os.Getuid(), os.Getgid())
	case "exit":
		code, err := strconv.Atoi(args[0])
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		os.Exit(code)
	case "cat":
		content, err := os.ReadFile(args[0])
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		os.Stdout.Write(content)
	case "ls":
		entries, err := os.ReadDir(args[0])
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		for _, entry := range entries {
			fmt.Println(entry.Name())
		}
	case "put":
		file, err := os.OpenFile(args[0], os.O_WRONLY, 0)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		if _, err := file.WriteString(strings.Join(args[1:], " ")); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		// A kernel setting under /proc has nothing to sync and refuses it as invalid.
		if err := file.Sync(); err != nil && !errors.Is(err, syscall.EINVAL) {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		file.Close()
	case "head":
		size, err := strconv.Atoi(args[1])
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		file, err := os.Open(args[0])
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		buf := make([]byte, size)
		n, err := io.ReadFull(file, buf)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		os.Stdout.Write(buf[:n])
		file.Close()
	case "noise":
		size, err := strconv.ParseInt(args[0], 10, 64)
		if err == nil {
			_, err = io.CopyN(os.Stdout, rand.NewChaCha8([32]byte{}), size)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
	case "console":
		console, err := os.OpenFile("/dev/console", os.O_WRONLY, 0)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		fmt.Fprintln(console, strings.Join(args, " "))
		console.Close()
	case "uname":
		var name syscall.Utsname
		if err := syscall.Uname(&name); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		fmt.Println(utsField(name.Release[:]))
		fmt.Println(utsField(name.Version[:]))
	case "shm":
		if err := sysvShm(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		fmt.Println("shm ok")
	case "random":
		var drawn [32]byte
		if _, err := crand.Read(drawn[:]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		fmt.Printf("%x\n", drawn)
	case "timers":
		const clockMonotonic = 1
		var finest syscall.Timespec
		if _, _, errno := syscall.Syscall(syscall.SYS_CLOCK_GETRES, clockMonotonic, uintptr(unsafe.Pointer(&finest)), 0); errno != 0 {
			fmt.Fprintln(os.Stderr, errno)
			os.Exit(2)
		}
		fmt.Println(finest.Nano())
	case "map-dax":
		was, err := mapDAX(args[0], strings.Join(args[1:], " "))
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		fmt.Println(was)
	case "ignore-term":
		signal.Ignore(syscall.SIGTERM)
		fmt.Println("ignoring SIGTERM")
		time.Sleep(time.Hour)
	case "probe":
		probe(args)
	case "mount-check":
		mountCheck(args[0])
		time.Sleep(time.Hour)
	case "pwd":
		cwd, err := os.Getwd()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		fmt.Println(cwd)
		time.Sleep(time.Hour)
	case "mount-check-once":
		mountCheck(args[0])
	case "disk-size":
		diskSize(args[0])
	case "make-tree":
		if err := makeTree(args[0]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
	case "list-tree":
		if err := listTree(args[0]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
	case "fill":
		fill(args[0])
	case "cut":
		size, err := strconv.ParseInt(args[1], 10, 64)
		if err == nil {
			err = os.Truncate(args[0], size)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
	case "mode":
		mode, err := strconv.ParseUint(args[1], 8, 32)
		if err == nil {
			err = os.Chmod(args[0], fs.FileMode(mode))
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
	case "remove":
		if err := os.Remove(args[0]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
	case "stat":
		info, err := os.Stat(args[0])
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		owner := info.Sys().(*syscall.Stat_t)
		fmt.Printf("mode=%04o uid=%d gid=%d\n", info.Mode().Perm()|specialBits(info.Mode()), owner.Uid, owner.Gid)
	case "dial":
		dial(args[0])
	case "listen":
		listen(args)
	case "greet":
		greet(args)
	case "ask":
		ask(args[0], strings.Join(args[1:], " "))
	case "greet-udp":
		greetUDP(args)
	case "ask-udp":
		askUDP(args[0])
	case "serve":
		serve(args[0])
	case "monitor":
		monitor(args[0])
	default:
		fmt.Fprintln(os.Stderr, "unknown command", name)
		os.Exit(2)
	}
}

// specialBits is the setuid, setgid and sticky bits of a mode in the numbers of chmod.
func specialBits(mode os.FileMode) os.FileMode {
	var bits os.FileMode
	if mode&os.ModeSetuid != 0 {
		bits |= 0o4000
	}
	if mode&os.ModeSetgid != 0 {
		bits |= 0o2000
	}
	if mode&os.ModeSticky != 0 {
		bits |= 0o1000
	}
	return bits
}

// makeTree makes the tree listTree prints, leaving it in the guest's page cache.
func makeTree(root string) error {
	type item struct {
		name     string
		mode     os.FileMode
		uid, gid int
		content  string
	}
	for _, d := range []item{{"src", 0o755, 0, 0, ""}, {"src/private", 0o700, 1000, 1001, ""}, {"src/shared", os.ModeSticky | 0o777, 0, 2000, ""}} {
		path := root + "/" + d.name
		if err := errors.Join(os.Mkdir(path, 0o700), os.Chown(path, d.uid, d.gid), os.Chmod(path, d.mode)); err != nil {
			return err
		}
	}
	for _, f := range []item{
		{"src/main.go", 0o644, 0, 0, "package main"},
		{"src/private/key", 0o600, 1000, 1001, "a secret of uid 1000"},
		{"src/run.sh", 0o755, 65532, 65532, "#!/bin/sh"},
		{"src/shared/setuid", os.ModeSetuid | 0o755, 1000, 1000, "x"},
		{"src/big", 0o640, 0, 2000, strings.Repeat("0123456789abcdef", 1<<18)},
	} {
		path := root + "/" + f.name
		if err := errors.Join(os.WriteFile(path, []byte(f.content), 0o600), os.Chown(path, f.uid, f.gid), os.Chmod(path, f.mode)); err != nil {
			return err
		}
	}
	return errors.Join(
		os.Symlink("src/main.go", root+"/relative"),
		os.Symlink("/etc/passwd", root+"/absolute"),
		os.Symlink("nowhere", root+"/src/dangling"),
		os.Lchown(root+"/relative", 1000, 1001),
		os.Link(root+"/src/main.go", root+"/hard"),
	)
}

// listTree prints each entry under root: its path, mode, owner, group and link count, and a file's
// size and hash or a link's target.
func listTree(root string) error {
	return filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || path == root {
			return err
		}
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		st := info.Sys().(*syscall.Stat_t)
		line := fmt.Sprintf("%s %s %d:%d", strings.TrimPrefix(path, root+"/"), info.Mode(), st.Uid, st.Gid)
		switch {
		case info.Mode().IsRegular():
			content, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			line += fmt.Sprintf(" links=%d size=%d sha256=%x", st.Nlink, len(content), sha256.Sum256(content))
		case info.Mode()&os.ModeSymlink != 0:
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			line += " -> " + target
		}
		fmt.Println(line)
		return nil
	})
}

// fill writes path until a write or its sync fails, and prints why.
func fill(path string) {
	file, err := os.Create(path)
	if err != nil {
		fmt.Println("error", err)
		return
	}
	defer file.Close()
	for chunk := make([]byte, 1<<20); err == nil; {
		if _, err = file.Write(chunk); err == nil {
			err = file.Sync()
		}
	}
	if errors.Is(err, syscall.ENOSPC) {
		fmt.Println("no space")
		return
	}
	fmt.Println("error", err)
}

// probe prints the program's identity and the named environment variables, and stays running.
func probe(names []string) {
	groups, err := os.Getgroups()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	sort.Ints(groups)
	fields := []string{fmt.Sprintf("uid=%d", os.Getuid()), fmt.Sprintf("gid=%d", os.Getgid()), fmt.Sprintf("groups=%v", groups)}
	for _, name := range names {
		fields = append(fields, name+"="+os.Getenv(name))
	}
	fmt.Println(strings.Join(fields, " "))
	time.Sleep(time.Hour)
}

// mountCheck prints whether path is a mount (its device is not its parent's), whether the
// filesystem under it is ext4 (the statfs magic 0xEF53), and whether a file written there and
// synced reads back. Each is false when it cannot be shown, and none needs /proc.
func mountCheck(path string) {
	var self, parent syscall.Stat_t
	mounted := syscall.Stat(path, &self) == nil && syscall.Stat(path+"/..", &parent) == nil && self.Dev != parent.Dev
	var fs syscall.Statfs_t
	ext4 := syscall.Statfs(path, &fs) == nil && uint32(fs.Type) == 0xEF53
	writable := false
	const want = "written-by-the-workload"
	name := path + "/mount-check"
	if err := os.WriteFile(name, []byte(want), 0o600); err == nil {
		if file, err := os.Open(name); err == nil {
			_ = file.Sync()
			file.Close()
		}
		got, err := os.ReadFile(name)
		writable = err == nil && string(got) == want
	}
	fmt.Printf("path=%s mounted=%t ext4=%t writable=%t\n", path, mounted, ext4, writable)
}

// diskSize prints the size of the filesystem under path, from statfs, and of the block device it
// is on, from the size in sectors the kernel keeps for the device number, both in bytes. The
// device size is -1 when sysfs does not show it.
func diskSize(path string) {
	var fs syscall.Statfs_t
	if err := syscall.Statfs(path, &fs); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	var self syscall.Stat_t
	if err := syscall.Stat(path, &self); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	device := int64(-1)
	major, minor := (self.Dev>>8)&0xfff, (self.Dev&0xff)|((self.Dev>>12)&0xfff00)
	if raw, err := os.ReadFile(fmt.Sprintf("/sys/dev/block/%d:%d/size", major, minor)); err == nil {
		if sectors, err := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64); err == nil {
			device = sectors * 512
		}
	}
	fmt.Printf("path=%s fs_bytes=%d device_bytes=%d\n", path, int64(fs.Blocks)*int64(fs.Bsize), device)
}

// utsField is the text of a NUL-terminated field of the kernel's utsname.
func utsField(field []int8) string {
	var text []byte
	for _, c := range field {
		if c == 0 {
			break
		}
		text = append(text, byte(c))
	}
	return string(text)
}

// dial prints how a TCP connection to the address ended: connected, refused when the peer answered
// with a reset, timeout when nothing answered, or the error otherwise.
func dial(address string) {
	conn, err := net.DialTimeout("tcp", address, 4*time.Second)
	var timeout net.Error
	switch {
	case err == nil:
		conn.Close()
		fmt.Println("connected")
	case errors.Is(err, syscall.ECONNREFUSED):
		fmt.Println("refused")
	case errors.As(err, &timeout) && timeout.Timeout():
		fmt.Println("timeout")
	default:
		fmt.Println("error", err)
	}
}

// ask connects to address, sends line and the empty line after it when line is not empty, and
// prints the first line of the answer, or how the connection ended without one.
func ask(address, line string) {
	conn, err := net.DialTimeout("tcp", address, 4*time.Second)
	var timeout net.Error
	if err == nil {
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(4 * time.Second))
		if line != "" {
			fmt.Fprintf(conn, "%s\r\n\r\n", line)
		}
		var answer string
		if answer, err = bufio.NewReader(conn).ReadString('\n'); err == nil {
			fmt.Println("got", strings.TrimSpace(answer))
			return
		}
	}
	switch {
	case errors.As(err, &timeout) && timeout.Timeout():
		fmt.Println("timeout")
	default:
		fmt.Println("closed", err)
	}
}

// greet answers each connection on the ports with one line that names the address it came to.
func greet(ports []string) {
	var wg sync.WaitGroup
	for _, port := range ports {
		listener, err := net.Listen("tcp", ":"+port)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		fmt.Println("greeting", port)
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				conn, err := listener.Accept()
				if err != nil {
					return
				}
				fmt.Fprintf(conn, "hello from %s\n", conn.LocalAddr())
				conn.Close()
			}
		}()
	}
	wg.Wait()
}

// greetUDP answers each datagram to the addresses with one line, from the address it came to.
func greetUDP(addresses []string) {
	var wg sync.WaitGroup
	for _, address := range addresses {
		conn, err := net.ListenPacket("udp", address)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		fmt.Println("greeting", address)
		wg.Add(1)
		go func() {
			defer wg.Done()
			buf := make([]byte, 64)
			for {
				_, from, err := conn.ReadFrom(buf)
				if err != nil {
					return
				}
				_, _ = conn.WriteTo([]byte("hello from "+address+"\n"), from)
			}
		}()
	}
	wg.Wait()
}

// askUDP sends the address a datagram and prints the answer's first line, or how it ended without one.
func askUDP(address string) {
	conn, err := net.DialTimeout("udp", address, 4*time.Second)
	if err == nil {
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(4 * time.Second))
		if _, err = conn.Write([]byte("hello?\n")); err == nil {
			var answer string
			if answer, err = bufio.NewReader(conn).ReadString('\n'); err == nil {
				fmt.Println("got", strings.TrimSpace(answer))
				return
			}
		}
	}
	var timeout net.Error
	if errors.As(err, &timeout) && timeout.Timeout() {
		fmt.Println("timeout")
		return
	}
	fmt.Println("closed", err)
}

// serve answers HTTP on the port for good: 200 to /ok, 500 to /broken and 404 to any other path.
func serve(port string) {
	listener, err := net.Listen("tcp", ":"+port)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	fmt.Println("serving", port)
	for {
		conn, err := listener.Accept()
		if err != nil {
			os.Exit(2)
		}
		go answer(conn)
	}
}

// answer reads one request line, answers it with the status of its path and closes.
func answer(conn net.Conn) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	line, _ := bufio.NewReader(conn).ReadString('\n')
	fields := strings.Fields(line)
	if len(fields) < 2 {
		return
	}
	status := "404 Not Found"
	switch fields[1] {
	case "/ok":
		status = "200 OK"
	case "/broken":
		status = "500 Internal Server Error"
	}
	fmt.Fprintf(conn, "HTTP/1.0 %s\r\nContent-Length: 0\r\n\r\n", status)
}

// listen binds every port, prints one line for each, then accepts and closes connections for good.
func listen(ports []string) {
	var wg sync.WaitGroup
	for _, port := range ports {
		listener, err := net.Listen("tcp", ":"+port)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		fmt.Println("listening", port)
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				conn, err := listener.Accept()
				if err != nil {
					return
				}
				conn.Close()
			}
		}()
	}
	wg.Wait()
}

// appendLine appends the line args[1:] to the file args[0], creating it.
func appendLine(args []string) {
	file, err := os.OpenFile(args[0], os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	if _, err := file.WriteString(strings.Join(args[1:], " ") + "\n"); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	// The line is there after the VM was killed.
	if err := errors.Join(file.Sync(), file.Close()); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
}

// sysvShm makes the calls x11vnc makes of System V shared memory: shmget of a private segment,
// shmat, a write and a read back through the mapping, shmdt and shmctl IPC_RMID. A kernel without
// CONFIG_SYSVIPC answers shmget with ENOSYS.
func sysvShm() error {
	const (
		ipcPrivate = 0
		ipcCreat   = 0o1000
		ipcRmid    = 0
		size       = 4096
	)
	id, _, errno := syscall.Syscall(syscall.SYS_SHMGET, ipcPrivate, size, ipcCreat|0o600)
	if errno != 0 {
		return fmt.Errorf("shmget: %w", errno)
	}
	defer syscall.Syscall(syscall.SYS_SHMCTL, id, ipcRmid, 0)
	addr, _, errno := syscall.Syscall(syscall.SYS_SHMAT, id, 0, 0)
	if errno != 0 {
		return fmt.Errorf("shmat: %w", errno)
	}
	defer syscall.Syscall(syscall.SYS_SHMDT, addr, 0, 0)
	mem := unsafe.Slice(*(**byte)(unsafe.Pointer(&addr)), size) // addr is the kernel's mapping, not a Go pointer
	copy(mem, "shared")
	if got := string(mem[:6]); got != "shared" {
		return fmt.Errorf("the segment read back %q", got)
	}
	return nil
}

// mapDAX maps the first page of a device DAX file, which is mapped in pages of 2 MiB and has no read
// or write, puts the line at the page's start and returns the one that was there.
func mapDAX(path, line string) (string, error) {
	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return "", err
	}
	defer file.Close()
	mem, err := syscall.Mmap(int(file.Fd()), 0, 2<<20, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED)
	if err != nil {
		return "", fmt.Errorf("map %s: %w", path, err)
	}
	was, _, _ := strings.Cut(string(mem[:256]), "\n")
	copy(mem, line+"\n")
	return strings.TrimRight(was, "\x00"), syscall.Munmap(mem)
}
