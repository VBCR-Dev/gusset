package isolate

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// directWorkerEnv re-execs this test binary as a minimal binary-IPC worker
// that runs the identical rs_spin integer loop directly, without nesting
// gusset.Handle, spawning a goroutine per request, or arming per-write
// cancellation watchers.
const (
	directWorkerEnv     = "GUSSET_ISOLATE_DIRECT_WORKER"
	directWorkerPoolEnv = "GUSSET_ISOLATE_DIRECT_POOL"

	directWireMagic   uint32 = 0x44495043 // "DIPC"
	directWireVersion uint32 = 1
	directFrameSize          = 16
)

// directWorkerMain reads fixed 16-byte requests {id uint64, iters uint64} on
// stdin, computes expectedSpinChecksum(iters) directly, and writes 16-byte
// responses {id uint64, checksum uint64} on stdout.
//
// When pool == 1 (serial baseline), requests execute inline in the read loop
// with zero per-request goroutine spawns. When pool > 1 (parallel baseline),
// a fixed pool of pool persistent goroutines is started once at startup.
func directWorkerMain() int {
	pool := 1
	if v := os.Getenv(directWorkerPoolEnv); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 1 && n <= 1024 {
			pool = n
		}
	}

	var hello [12]byte
	binary.BigEndian.PutUint32(hello[0:4], directWireMagic)
	binary.BigEndian.PutUint32(hello[4:8], directWireVersion)
	binary.BigEndian.PutUint32(hello[8:12], uint32(pool))
	if _, err := os.Stdout.Write(hello[:]); err != nil {
		fmt.Fprintln(os.Stderr, "direct-worker hello:", err)
		return 1
	}

	br := bufio.NewReaderSize(os.Stdin, 4096)
	if pool == 1 {
		var req [directFrameSize]byte
		var resp [directFrameSize]byte
		for {
			if _, err := io.ReadFull(br, req[:]); err != nil {
				if errors.Is(err, io.EOF) {
					return 0
				}
				fmt.Fprintln(os.Stderr, "direct-worker read:", err)
				return 1
			}
			id := binary.BigEndian.Uint64(req[0:8])
			iters := binary.BigEndian.Uint64(req[8:16])
			acc := expectedSpinChecksum(iters)
			binary.BigEndian.PutUint64(resp[0:8], id)
			binary.BigEndian.PutUint64(resp[8:16], acc)
			if _, err := os.Stdout.Write(resp[:]); err != nil {
				fmt.Fprintln(os.Stderr, "direct-worker write:", err)
				return 1
			}
		}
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
			var resp [directFrameSize]byte
			for j := range jobs {
				acc := expectedSpinChecksum(j.iters)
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

	var req [directFrameSize]byte
	for {
		if _, err := io.ReadFull(br, req[:]); err != nil {
			close(jobs)
			wg.Wait()
			if errors.Is(err, io.EOF) {
				return 0
			}
			fmt.Fprintln(os.Stderr, "direct-worker read:", err)
			return 1
		}
		jobs <- job{
			id:    binary.BigEndian.Uint64(req[0:8]),
			iters: binary.BigEndian.Uint64(req[8:16]),
		}
	}
}

type directWaiter struct {
	slot uint64
	ch   chan uint64
}

// directProc is the host client for directWorkerMain: a fixed pool of
// pre-allocated waiter slots, a single write mutex, and a single reader
// goroutine — zero per-request goroutines and zero per-write deadline watchers.
type directProc struct {
	cmd       *exec.Cmd
	stdin     io.WriteCloser
	stdout    io.ReadCloser
	wmu       sync.Mutex
	wbuf      [directFrameSize]byte
	free      chan *directWaiter
	waiters   []*directWaiter
	done      chan struct{}
	readErr   error
	closeOnce sync.Once
	closeErr  error
}

func startDirectProc(tb testing.TB, pool int) *directProc {
	tb.Helper()
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(),
		directWorkerEnv+"=1",
		directWorkerPoolEnv+"="+strconv.Itoa(pool),
	)
	var stderr lockedBuffer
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
		tb.Fatalf("Start direct worker: %v", err)
	}

	var hello [12]byte
	if _, err := io.ReadFull(stdout, hello[:]); err != nil {
		_ = stdin.Close()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		tb.Fatalf("direct worker handshake: %v\nworker stderr:\n%s", err, stderr.String())
	}
	magic := binary.BigEndian.Uint32(hello[0:4])
	ver := binary.BigEndian.Uint32(hello[4:8])
	gotPool := int(binary.BigEndian.Uint32(hello[8:12]))
	if magic != directWireMagic || ver != directWireVersion || gotPool != pool {
		_ = stdin.Close()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		tb.Fatalf("direct worker hello = (%#x, v%d, pool=%d), want (%#x, v%d, pool=%d)",
			magic, ver, gotPool, directWireMagic, directWireVersion, pool)
	}

	p := &directProc{
		cmd:     cmd,
		stdin:   stdin,
		stdout:  stdout,
		free:    make(chan *directWaiter, pool),
		waiters: make([]*directWaiter, pool),
		done:    make(chan struct{}),
	}
	for i := range pool {
		w := &directWaiter{slot: uint64(i), ch: make(chan uint64, 1)}
		p.waiters[i] = w
		p.free <- w
	}

	go p.readLoop()
	tb.Cleanup(func() { _ = p.Close() })
	return p
}

func (p *directProc) readLoop() {
	defer close(p.done)
	br := bufio.NewReaderSize(p.stdout, 4096)
	var resp [directFrameSize]byte
	for {
		if _, err := io.ReadFull(br, resp[:]); err != nil {
			p.readErr = err
			return
		}
		slot := binary.BigEndian.Uint64(resp[0:8])
		acc := binary.BigEndian.Uint64(resp[8:16])
		if slot >= uint64(len(p.waiters)) {
			p.readErr = fmt.Errorf("direct worker returned invalid slot %d", slot)
			return
		}
		p.waiters[slot].ch <- acc
	}
}

func (p *directProc) Call(iters uint64) (uint64, error) {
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

func (p *directProc) Close() error {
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

// TestDirectWorkerSpinParity verifies that DirectIPC matches rs_spin
// checksums across all crossover work sizes both serially and concurrently,
// and that the DirectIPC crossover benchmarks emit cpu-ns/op metrics.
func TestDirectWorkerSpinParity(t *testing.T) {
	t.Run("serial", func(t *testing.T) {
		p := startDirectProc(t, 1)
		for _, iters := range crossoverWorkSizes {
			want := expectedSpinChecksum(uint64(iters))
			got, err := p.Call(uint64(iters))
			if err != nil {
				t.Fatalf("DirectIPC serial Call(%d) failed: %v", iters, err)
			}
			if got != want {
				t.Fatalf("DirectIPC serial Call(%d) = %#x, want %#x", iters, got, want)
			}
		}
	})

	t.Run("parallel", func(t *testing.T) {
		pool := crossoverPoolSize()
		p := startDirectProc(t, pool)
		var wg sync.WaitGroup
		for _, iters := range crossoverWorkSizes {
			want := expectedSpinChecksum(uint64(iters))
			for range pool {
				wg.Add(1)
				go func(n uint64, want uint64) {
					defer wg.Done()
					got, err := p.Call(n)
					if err != nil {
						t.Errorf("DirectIPC parallel Call(%d) failed: %v", n, err)
						return
					}
					if got != want {
						t.Errorf("DirectIPC parallel Call(%d) = %#x, want %#x", n, got, want)
					}
				}(uint64(iters), want)
			}
		}
		wg.Wait()
	})

	t.Run("bench_arms_emit_cpu_metric", func(t *testing.T) {
		cmd := exec.Command(
			os.Args[0],
			"-test.run=^$",
			"-test.bench=^(BenchmarkCrossoverSerial|BenchmarkCrossoverParallel)/DirectIPC/noop$",
			"-test.benchtime=1x",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("DirectIPC crossover benchmark failed: %v\n%s", err, out)
		}
		seen := make(map[string]string)
		for line := range strings.SplitSeq(string(out), "\n") {
			if !strings.HasPrefix(line, "BenchmarkCrossover") {
				continue
			}
			fields := strings.Fields(line)
			if len(fields) == 0 {
				continue
			}
			name := stripIsolateBenchCPUSuffix(fields[0])
			seen[name] = line
			if !strings.Contains(line, "cpu-ns/op") {
				t.Errorf("%s missing cpu-ns/op metric in row: %s", name, line)
			}
		}
		for _, want := range []string{
			"BenchmarkCrossoverSerial/DirectIPC/noop",
			"BenchmarkCrossoverParallel/DirectIPC/noop",
		} {
			if _, ok := seen[want]; !ok {
				t.Errorf("missing expected benchmark arm %s\noutput:\n%s", want, out)
			}
		}
	})
}
