package blockpernode

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/medik8s/storage-based-remediation/v5/internal/sbdprotocol"
)

type fakeProbeDevice struct {
	mu       sync.Mutex
	frame    sbdprotocol.PerNodeHeartbeat
	writeErr error
	readErr  error
	block    chan struct{}
	once     sync.Once
	writes   atomic.Int32
	reads    atomic.Int32
}

func (d *fakeProbeDevice) WriteFrame(h sbdprotocol.PerNodeHeartbeat) error {
	d.writes.Add(1)
	if d.block != nil {
		<-d.block
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.writeErr != nil {
		return d.writeErr
	}
	d.frame = h
	return nil
}

func (d *fakeProbeDevice) Read() (sbdprotocol.PerNodeHeartbeat, error) {
	d.reads.Add(1)
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.readErr != nil {
		return sbdprotocol.PerNodeHeartbeat{}, d.readErr
	}
	return d.frame, nil
}

func (d *fakeProbeDevice) Close() error { return nil }

func (d *fakeProbeDevice) release() {
	if d.block != nil {
		d.once.Do(func() { close(d.block) })
	}
}

func testProducer() sbdprotocol.Producer {
	return sbdprotocol.Producer{BootID: uuid.New(), Incarnation: uuid.New()}
}

func TestProbeAttemptAdvancesCompletedSequence(t *testing.T) {
	device := &fakeProbeDevice{}
	p, err := NewProbe(device, time.Second, time.Second, 3, testProducer())
	if err != nil {
		t.Fatal(err)
	}
	first, err := p.attempt()
	if err != nil {
		t.Fatal(err)
	}
	if first.Sequence != 1 || first.CompletedSequence != 0 {
		t.Fatalf("first frame = %+v", first)
	}
	p.recordSuccess(first)
	second, err := p.attempt()
	if err != nil {
		t.Fatal(err)
	}
	if second.Sequence != 2 || second.CompletedSequence != 1 {
		t.Fatalf("second frame = %+v, want sequence 2 and completed 1", second)
	}
	if second.Timestamp < first.Timestamp {
		t.Fatalf("probe timestamp moved backwards: %d -> %d", first.Timestamp, second.Timestamp)
	}
}

func TestProbeReadBackMismatchDoesNotAdvance(t *testing.T) {
	device := &fakeProbeDevice{readErr: fmt.Errorf("read failed")}
	p, err := NewProbe(device, time.Second, time.Second, 2, testProducer())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.attempt(); err == nil {
		t.Fatal("expected read-back failure")
	}
	if status := p.Status(); status.Completed != 0 || status.Sequence != 0 || status.Healthy {
		t.Fatalf("failure advanced state: %+v", status)
	}
}

func TestProbeTimeoutKeepsOneOperationInFlight(t *testing.T) {
	device := &fakeProbeDevice{block: make(chan struct{})}
	p, err := NewProbe(device, 10*time.Millisecond, 5*time.Millisecond, 2, testProducer())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { p.Run(ctx); close(done) }()
	defer func() {
		cancel()
		device.release()
		<-done
	}()
	deadline := time.Now().Add(time.Second)
	for {
		status := p.Status()
		if status.Failures >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("probe did not reach failure threshold: %+v", status)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if got := device.writes.Load(); got != 1 {
		t.Fatalf("blocked probe writes = %d, want one outstanding operation", got)
	}
	if status := p.Status(); status.Healthy || status.Reason != ProbeReasonStorageUnhealthy {
		t.Fatalf("blocked probe status = %+v", status)
	}
}

func TestProbeLateResultCannotRestoreHealth(t *testing.T) {
	device := &fakeProbeDevice{block: make(chan struct{})}
	p, err := NewProbe(device, 50*time.Millisecond, 5*time.Millisecond, 2, testProducer())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { p.Run(ctx); close(done) }()
	defer func() {
		cancel()
		device.release()
		<-done
	}()
	deadline := time.Now().Add(time.Second)
	for p.Status().Failures < 2 {
		if time.Now().After(deadline) {
			t.Fatalf("probe did not fail: %+v", p.Status())
		}
		time.Sleep(5 * time.Millisecond)
	}
	device.release()
	time.Sleep(10 * time.Millisecond)
	if status := p.Status(); status.Healthy || status.Completed != 0 {
		t.Fatalf("late result restored health: %+v", status)
	}
}

func TestOpenProbeClassifiesMissingAndUnattached(t *testing.T) {
	if device, reason, err := OpenProbe("", true); device != nil || reason != ProbeReasonNotProvisioned || err == nil {
		t.Fatalf("empty path = %v, %s, %v", device, reason, err)
	}
	if device, reason, err := OpenProbe("/definitely/not/a/probe", true); device != nil || reason != ProbeReasonNotAttached || err == nil {
		t.Fatalf("missing device = %v, %s, %v", device, reason, err)
	}
}
