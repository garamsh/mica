package driver

import (
	"fmt"
	"io"

	driverv1alpha1 "github.com/garamsh/mica/lib/computerapi/driver/v1alpha1"
	monitorv1alpha1 "github.com/garamsh/mica/lib/computerapi/monitor/v1alpha1"
)

// Memory is the memory a monitor's driver writes its frames to, which the guest may change at any
// time, also while it is read.
type Memory struct {
	// Pool names it, and Path is the device or file to map in the guest.
	Pool      uint64
	Path      string
	Slots     uint32
	SlotBytes uint64
	// At reads it, with the first slot at 0. A map of it would end the process where the file was cut
	// short, so it is only read.
	At io.ReaderAt
}

func (m *Memory) message() *driverv1alpha1.SharedMemory {
	if m == nil {
		return nil
	}
	return &driverv1alpha1.SharedMemory{Pool: m.Pool, Path: m.Path, Slots: m.Slots, SlotBytes: m.SlotBytes}
}

// PictureBytes is the size of a frame's picture in rows with nothing between them.
func PictureBytes(s *monitorv1alpha1.Size) uint64 {
	return uint64(s.GetWidth()) * uint64(s.GetHeight()) * pixel
}

// Copy copies rows of the picture of a frame the Listener was given to dst, from one on and with nothing
// between them. dst holds them, and the frame has them.
func (m *Memory) Copy(dst []byte, f *monitorv1alpha1.Frame, from, rows int) error {
	row, stride := int(f.GetSize().GetWidth())*pixel, int64(f.GetStride())
	if from < 0 || rows < 0 || from+rows > int(f.GetSize().GetHeight()) || len(dst) < rows*row {
		return fmt.Errorf("%d rows from %d of a picture of %d are copied to %d bytes", rows, from, f.GetSize().GetHeight(), len(dst))
	}
	at := int64(f.GetSlot().GetSlot())*int64(m.SlotBytes) + int64(from)*stride
	if stride == int64(row) {
		return m.read(dst[:rows*row], at)
	}
	for y := range rows {
		if err := m.read(dst[y*row:(y+1)*row], at+int64(y)*stride); err != nil {
			return err
		}
	}
	return nil
}

func (m *Memory) read(dst []byte, at int64) error {
	if n, err := m.At.ReadAt(dst, at); n < len(dst) {
		return fmt.Errorf("read the shared memory: %w", err)
	}
	return nil
}
