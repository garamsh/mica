// Command sound is a program that plays and records with the sound server PULSE_SERVER names, and tells the
// time by the clock of the machine it runs on:
//
//	sound play            plays every mark of e2e/plugins/mark, one each 20 ms and a little, and writes how
//	                      many samples the sound server kept of it, and for each mark when it gave it
//	sound record SECONDS  writes "records", and then for each piece of a mark that it hears the place of its
//	                      first sample, how many samples it has and when it came
//	sound clock PORT      answers each byte that comes to the vsock port with the time
package main

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"os"
	"strconv"
	"time"

	"github.com/jfreymuth/pulse"
	"github.com/jfreymuth/pulse/proto"
	"golang.org/x/sys/unix"

	"github.com/garamsh/mica/e2e/plugins/mark"
)

const (
	rate = 48000
	// period is how many samples the program has the sound server take and give at a time, 2.7 ms: its least.
	period = 128
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string) error {
	switch {
	case len(args) == 1 && args[0] == "play":
		return play()
	case len(args) == 2 && args[0] == "record":
		seconds, err := strconv.Atoi(args[1])
		if err != nil {
			return err
		}
		return record(time.Duration(seconds) * time.Second)
	case len(args) == 2 && args[0] == "clock":
		port, err := strconv.ParseUint(args[1], 10, 32)
		if err != nil {
			return err
		}
		return clock(uint32(port))
	}
	return fmt.Errorf("sound does not know %q", args)
}

func play() error {
	client, err := pulse.NewClient()
	if err != nil {
		return err
	}
	defer client.Close()
	var given [mark.Count]time.Duration
	// The marks are at another place of a period each.
	position, number, next := 0, 0, rate/10
	var rest []int16
	stream, err := client.NewPlayback(pulse.Int16Reader(func(samples []int16) (int, error) {
		now := mark.Now()
		for i := 0; i+1 < len(samples); i += 2 {
			if position == next && number < mark.Count {
				given[number] = now
				number++
				rest = mark.Sound(number)
				next += rate/50 + number*37%period
			}
			samples[i], samples[i+1] = 0, 0
			if len(rest) > 0 {
				samples[i], samples[i+1] = rest[0], rest[0]
				rest = rest[1:]
			}
			position++
		}
		if number == mark.Count && position > next+rate/5 {
			return 0, pulse.EndOfData
		}
		return len(samples) &^ 1, nil
	}), pulse.PlaybackSampleRate(rate), pulse.PlaybackStereo, pulse.PlaybackLatency(float64(period)/rate))
	if err != nil {
		return err
	}
	stream.Start()
	// What the server keeps goes up and down by a period, and the most is what a new sample waits behind.
	var kept int64
	for range 20 {
		time.Sleep(3 * time.Millisecond)
		var has proto.GetPlaybackLatencyReply
		if err := client.RawRequest(&proto.GetPlaybackLatency{StreamIndex: stream.StreamIndex()}, &has); err != nil {
			return err
		}
		kept = max(kept, (has.WriteIndex-has.ReadIndex)/4)
	}
	stream.Drain()
	for stream.Running() {
		time.Sleep(10 * time.Millisecond)
	}
	if err := stream.Error(); err != nil {
		return err
	}
	out := bufio.NewWriter(os.Stdout)
	fmt.Fprintln(out, kept)
	for i, at := range given {
		fmt.Fprintln(out, i+1, int64(at))
	}
	return out.Flush()
}

func record(long time.Duration) error {
	client, err := pulse.NewClient()
	if err != nil {
		return err
	}
	defer client.Close()
	var finder mark.Finder
	begun := false
	stream, err := client.NewRecord(pulse.Int16Writer(func(samples []int16) (int, error) {
		if !begun {
			begun = true
			fmt.Println("records")
		}
		heard, err := finder.Take(samples, mark.Now())
		for _, h := range heard {
			fmt.Println(h.Number, h.From, h.Samples, int64(h.At))
		}
		if err != nil {
			fmt.Println(err)
		}
		return len(samples), err
	}), pulse.RecordSampleRate(rate), pulse.RecordMono, pulse.RecordLatency(float64(period)/rate))
	if err != nil {
		return err
	}
	stream.Start()
	time.Sleep(long)
	stream.Stop()
	return stream.Error()
}

func clock(port uint32) error {
	listener, err := unix.Socket(unix.AF_VSOCK, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return err
	}
	if err := unix.Bind(listener, &unix.SockaddrVM{CID: unix.VMADDR_CID_ANY, Port: port}); err != nil {
		return err
	}
	if err := unix.Listen(listener, 1); err != nil {
		return err
	}
	fmt.Println("listens")
	for {
		conn, _, err := unix.Accept(listener)
		if err != nil {
			return err
		}
		for asked := make([]byte, 1); ; {
			if n, err := unix.Read(conn, asked); n != 1 || err != nil {
				break
			}
			if _, err := unix.Write(conn, binary.LittleEndian.AppendUint64(nil, uint64(mark.Now()))); err != nil {
				break
			}
		}
		_ = unix.Close(conn)
	}
}
