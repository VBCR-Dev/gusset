package ffibench

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"testing"
	"time"
)

const (
	directOOPWorkerEnv     = "FFIBENCH_OOP_WORKER"
	directOOPWorkerPoolEnv = "FFIBENCH_OOP_POOL"

	directOOPMagic     uint32 = 0x464F4F50 // "FOOP"
	directOOPVersion   uint32 = 1
	directOOPFrameSize        = 16
)

func TestMain(m *testing.M) {
	if os.Getenv(directOOPWorkerEnv) == "1" {
		os.Exit(directOOPWorkerMain())
	}
	os.Exit(m.Run())
}

// directOOPWorkerMain runs in a child process and executes Spin(iters)
// (rs_spin in libffibench.a) directly on a fixed pool of worker goroutines
// over binary pipes, without nesting gusset.Handle or spawning per-request
// goroutines.
func directOOPWorkerMain() int {
	pool := poolSize()
	if v := os.Getenv(directOOPWorkerPoolEnv); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 1 && n <= 1024 {
			pool = n
		}
	}

	var hello [12]byte
	binary.BigEndian.PutUint32(hello[0:4], directOOPMagic)
	binary.BigEndian.PutUint32(hello[4:8], directOOPVersion)
	binary.BigEndian.PutUint32(hello[8:12], uint32(pool))
	if _, err := os.Stdout.Write(hello[:]); err != nil {
		fmt.Fprintln(os.Stderr, "oop-worker hello:", err)
		return 1
	}

	type job struct {
		id    uint64
		iters uint64
	}
	jobs := make(chan job, pool*2)
	var wmu sync.Mutex
	var wg sync.WaitGroup
	for range pool {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var resp [directOOPFrameSize]byte
			for j := range jobs {
				acc := Spin(j.iters)
				binary.BigEndian.PutUint64(resp[0:8], j.id)
				binary.BigEndian.PutUint64(resp[8:16], acc)
				wmu.Lock()
				_, err := os.Stdout.Write(resp[:])
				wmu.Unlock()
				if err != nil {
					return
				}
			}
		}()
	}

	br := bufio.NewReaderSize(os.Stdin, 4096)
	var req [directOOPFrameSize]byte
	for {
		if _, err := io.ReadFull(br, req[:]); err != nil {
			close(jobs)
			wg.Wait()
			if errors.Is(err, io.EOF) {
				return 0
			}
			fmt.Fprintln(os.Stderr, "oop-worker read:", err)
			return 1
		}
		jobs <- job{
			id:    binary.BigEndian.Uint64(req[0:8]),
			iters: binary.BigEndian.Uint64(req[8:16]),
		}
	}
}

type directOOPWaiter struct {
	slot uint64
	ch   chan uint64
}

type directOOPProc struct {
	cmd       *exec.Cmd
	stdin     io.WriteCloser
	stdout    io.ReadCloser
	wmu       sync.Mutex
	wbuf      [directOOPFrameSize]byte
	free      chan *directOOPWaiter
	waiters   []*directOOPWaiter
	done      chan struct{}
	readErr   error
	closeOnce sync.Once
	closeErr  error
}

func startDirectOOPProc(tb testing.TB, pool int) *directOOPProc {
	tb.Helper()
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(),
		directOOPWorkerEnv+"=1",
		directOOPWorkerPoolEnv+"="+strconv.Itoa(pool),
	)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		tb.Fatalf("StdinPipe: %v", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		tb.Fatalf("StdoutPipe: %v", err)
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		tb.Fatalf("Start oop worker: %v", err)
	}

	var hello [12]byte
	if _, err := io.ReadFull(stdout, hello[:]); err != nil {
		_ = stdin.Close()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		tb.Fatalf("oop worker handshake: %v\nworker stderr:\n%s", err, stderr.String())
	}
	magic := binary.BigEndian.Uint32(hello[0:4])
	ver := binary.BigEndian.Uint32(hello[4:8])
	gotPool := int(binary.BigEndian.Uint32(hello[8:12]))
	if magic != directOOPMagic || ver != directOOPVersion || gotPool != pool {
		_ = stdin.Close()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		tb.Fatalf("oop worker hello = (%#x, v%d, pool=%d), want (%#x, v%d, pool=%d)",
			magic, ver, gotPool, directOOPMagic, directOOPVersion, pool)
	}

	p := &directOOPProc{
		cmd:     cmd,
		stdin:   stdin,
		stdout:  stdout,
		free:    make(chan *directOOPWaiter, pool),
		waiters: make([]*directOOPWaiter, pool),
		done:    make(chan struct{}),
	}
	for i := range pool {
		w := &directOOPWaiter{slot: uint64(i), ch: make(chan uint64, 1)}
		p.waiters[i] = w
		p.free <- w
	}

	go p.readLoop()
	tb.Cleanup(func() { _ = p.Close() })
	return p
}

func (p *directOOPProc) readLoop() {
	defer close(p.done)
	br := bufio.NewReaderSize(p.stdout, 4096)
	var resp [directOOPFrameSize]byte
	for {
		if _, err := io.ReadFull(br, resp[:]); err != nil {
			p.readErr = err
			return
		}
		slot := binary.BigEndian.Uint64(resp[0:8])
		acc := binary.BigEndian.Uint64(resp[8:16])
		if slot >= uint64(len(p.waiters)) {
			p.readErr = fmt.Errorf("oop worker returned invalid slot %d", slot)
			return
		}
		p.waiters[slot].ch <- acc
	}
}

func (p *directOOPProc) Call(iters uint64) (uint64, error) {
	w := <-p.free
	p.wmu.Lock()
	binary.BigEndian.PutUint64(p.wbuf[0:8], w.slot)
	binary.BigEndian.PutUint64(p.wbuf[8:16], iters)
	_, err := p.stdin.Write(p.wbuf[:])
	p.wmu.Unlock()
	if err != nil {
		p.free <- w
		return 0, err
	}
	select {
	case acc := <-w.ch:
		p.free <- w
		return acc, nil
	case <-p.done:
		p.free <- w
		if p.readErr != nil {
			return 0, p.readErr
		}
		return 0, io.EOF
	}
}

func (p *directOOPProc) Close() error {
	p.closeOnce.Do(func() {
		_ = p.stdin.Close()
		waitCh := make(chan error, 1)
		go func() {
			<-p.done
			_ = p.stdout.Close()
			waitCh <- p.cmd.Wait()
		}()
		select {
		case p.closeErr = <-waitCh:
		case <-time.After(5 * time.Second):
			_ = p.cmd.Process.Kill()
			p.closeErr = <-waitCh
		}
	})
	return p.closeErr
}

func TestDirectOOPWorkerParity(t *testing.T) {
	p := startDirectOOPProc(t, poolSize())

	for _, iters := range []uint64{0, 1, 1_000, 10_000} {
		want := Spin(iters)
		got, err := p.Call(iters)
		if err != nil {
			t.Fatalf("Call(%d) failed: %v", iters, err)
		}
		if got != want {
			t.Fatalf("Call(%d) = %#x, want %#x", iters, got, want)
		}
	}

	const conc = 128
	want := Spin(1_000)
	var wg sync.WaitGroup
	for range conc {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, err := p.Call(1_000)
			if err != nil {
				t.Errorf("concurrent Call failed: %v", err)
				return
			}
			if got != want {
				t.Errorf("concurrent Call = %#x, want %#x", got, want)
			}
		}()
	}
	wg.Wait()
}
