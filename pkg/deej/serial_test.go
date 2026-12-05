package deej

import (
	"errors"
	"io"
	"io/ioutil"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest"
	"go.uber.org/zap/zaptest/observer"
)

const (
	fakeDeejLine    = "512|512|512|512|512|512|512|512\r\n"
	fakeSliderCount = 8
)

var errFakeUnplugged = errors.New("device unplugged")

// fakeSerialEnv simulates the serial ports of a machine. like on windows, a port can only be
// open once at a time, and closing a port interrupts a pending read
type fakeSerialEnv struct {
	mu sync.Mutex

	// port name -> "arduino" (sends deej lines), "silent" (sends garbage) or "mute" (sends nothing)
	devices   map[string]string
	busy      map[string]bool          // held open by some other program
	openDelay map[string]time.Duration // the next open of this port hangs this long
	openPorts map[string]*fakeSerialPort

	// like on linux: closing a port doesn't interrupt a pending read
	closeKeepsReadsBlocked bool

	openAttempts map[string]int
	opens        map[string]int // successful opens per port
	selfBusy     int            // opens refused because deej itself already had the port open
	maxOpen      int            // most ports deej had open at the same time
	listCalls    int
}

func newFakeSerialEnv() *fakeSerialEnv {
	return &fakeSerialEnv{
		devices:      map[string]string{},
		busy:         map[string]bool{},
		openDelay:    map[string]time.Duration{},
		openPorts:    map[string]*fakeSerialPort{},
		openAttempts: map[string]int{},
		opens:        map[string]int{},
	}
}

func (env *fakeSerialEnv) plug(name string, kind string) {
	env.mu.Lock()
	defer env.mu.Unlock()

	env.devices[name] = kind
}

func (env *fakeSerialEnv) unplug(name string) {
	env.mu.Lock()
	defer env.mu.Unlock()

	delete(env.devices, name)

	if port, ok := env.openPorts[name]; ok {
		port.writer.CloseWithError(errFakeUnplugged)
	}
}

// glitch makes the open port fail to read while the device stays plugged in
func (env *fakeSerialEnv) glitch(name string) {
	env.mu.Lock()
	defer env.mu.Unlock()

	if port, ok := env.openPorts[name]; ok {
		port.writer.CloseWithError(errors.New("read glitch"))
	}
}

func (env *fakeSerialEnv) attempts(name string) int {
	env.mu.Lock()
	defer env.mu.Unlock()

	return env.openAttempts[name]
}

func (env *fakeSerialEnv) openPort(name string, baudRate int) (io.ReadWriteCloser, error) {
	env.mu.Lock()
	env.openAttempts[name]++
	delay := env.openDelay[name]
	delete(env.openDelay, name)
	env.mu.Unlock()

	// some ports (e.g. bluetooth ones on windows) take seconds to open
	time.Sleep(delay)

	env.mu.Lock()
	defer env.mu.Unlock()

	kind, ok := env.devices[name]
	if !ok {
		return nil, os.ErrNotExist
	}

	if env.busy[name] {
		return nil, os.ErrPermission
	}

	if _, alreadyOpen := env.openPorts[name]; alreadyOpen {
		env.selfBusy++
		return nil, os.ErrPermission
	}

	reader, writer := io.Pipe()
	port := &fakeSerialPort{
		name:   name,
		env:    env,
		reader: reader,
		writer: writer,
		stop:   make(chan struct{}),
	}

	env.openPorts[name] = port
	env.opens[name]++
	if len(env.openPorts) > env.maxOpen {
		env.maxOpen = len(env.openPorts)
	}

	switch kind {
	case "arduino":
		go port.stream(fakeDeejLine, 2*time.Millisecond)
	case "silent":
		go port.stream("not a deej line\r\n", 2*time.Millisecond)
	}

	return port, nil
}

func (env *fakeSerialEnv) listPorts() ([]string, error) {
	env.mu.Lock()
	defer env.mu.Unlock()

	env.listCalls++

	ports := []string{}
	for name := range env.devices {
		ports = append(ports, name)
	}

	sort.Strings(ports)
	return ports, nil
}

func (env *fakeSerialEnv) released(port *fakeSerialPort) {
	env.mu.Lock()
	defer env.mu.Unlock()

	if env.openPorts[port.name] == port {
		delete(env.openPorts, port.name)
	}
}

func (env *fakeSerialEnv) snapshot() (open []string, opens map[string]int, selfBusy int, maxOpen int, listCalls int) {
	env.mu.Lock()
	defer env.mu.Unlock()

	for name := range env.openPorts {
		open = append(open, name)
	}

	sort.Strings(open)

	opens = map[string]int{}
	for name, count := range env.opens {
		opens[name] = count
	}

	return open, opens, env.selfBusy, env.maxOpen, env.listCalls
}

type fakeSerialPort struct {
	name   string
	env    *fakeSerialEnv
	reader *io.PipeReader
	writer *io.PipeWriter
	stop   chan struct{}
	once   sync.Once
}

func (port *fakeSerialPort) Read(b []byte) (int, error) {
	return port.reader.Read(b)
}

func (port *fakeSerialPort) Write(b []byte) (int, error) {
	return len(b), nil
}

func (port *fakeSerialPort) Close() error {
	port.once.Do(func() {
		close(port.stop)

		port.env.mu.Lock()
		interruptsReads := !port.env.closeKeepsReadsBlocked
		port.env.mu.Unlock()

		if interruptsReads {
			port.reader.CloseWithError(errors.New("port closed"))
		}

		port.env.released(port)
	})

	return nil
}

func (port *fakeSerialPort) stream(line string, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-port.stop:
			return
		case <-ticker.C:
			if _, err := port.writer.Write([]byte(line)); err != nil {
				return
			}
		}
	}
}

type recordingNotifier struct {
	mu     sync.Mutex
	titles []string
}

func (n *recordingNotifier) Notify(title string, message string) {
	n.mu.Lock()
	defer n.mu.Unlock()

	n.titles = append(n.titles, title)
}

func (n *recordingNotifier) count(title string) int {
	n.mu.Lock()
	defer n.mu.Unlock()

	count := 0
	for _, t := range n.titles {
		if t == title {
			count++
		}
	}

	return count
}

type serialHarness struct {
	t        *testing.T
	env      *fakeSerialEnv
	config   *CanonicalConfig
	notifier *recordingNotifier
	sio      *SerialIO
	events   int64
}

var fastSerialTimings = serialTimings{
	validationTimeout: 200 * time.Millisecond,
	searchInterval:    10 * time.Millisecond,
	probeBackoffMin:   20 * time.Millisecond,
	probeBackoffMax:   50 * time.Millisecond,
	retryDelayMin:     10 * time.Millisecond,
	retryDelayMax:     80 * time.Millisecond,
	stopTimeout:       time.Second,
	readerExitTimeout: 100 * time.Millisecond,
	resyncDelay:       5 * time.Millisecond,
}

func newSerialHarness(t *testing.T, configuredPort string, autoDetect bool) *serialHarness {
	logger := zaptest.NewLogger(t).Sugar()
	notifier := &recordingNotifier{}

	config := &CanonicalConfig{
		SliderMapping:       newSliderMap(),
		NoiseReductionLevel: "default",
		AutoDetectArduino:   autoDetect,
		logger:              logger,
		notifier:            notifier,
		reloadConsumers:     []chan bool{},
		stopWatcherChannel:  make(chan bool),
	}

	config.ConnectionInfo.COMPort = configuredPort
	config.ConnectionInfo.BaudRate = 9600

	d := &Deej{
		logger:      logger,
		notifier:    notifier,
		config:      config,
		stopChannel: make(chan bool),
	}

	sio, err := NewSerialIO(d, logger)
	if err != nil {
		t.Fatalf("create serial io: %v", err)
	}

	env := newFakeSerialEnv()
	sio.timings = fastSerialTimings
	sio.openPort = env.openPort
	sio.listPorts = env.listPorts
	sio.canListPorts = true
	d.serial = sio

	h := &serialHarness{t: t, env: env, config: config, notifier: notifier, sio: sio}

	events := sio.SubscribeToSliderMoveEvents()
	go func() {
		for range events {
			atomic.AddInt64(&h.events, 1)
		}
	}()

	t.Cleanup(sio.Stop)

	return h
}

// observeLogs captures the serial logs instead of sending them to the test log. it also keeps
// goroutines that outlive a test on purpose (e.g. a session abandoned by Stop) from logging to it
func (h *serialHarness) observeLogs() *observer.ObservedLogs {
	core, logs := observer.New(zapcore.DebugLevel)
	h.sio.logger = zap.New(core).Sugar()

	return logs
}

func (h *serialHarness) openNow() []string {
	open, _, _, _, _ := h.env.snapshot()
	return open
}

func (h *serialHarness) opensOf(port string) int {
	_, opens, _, _, _ := h.env.snapshot()
	return opens[port]
}

func (h *serialHarness) eventCount() int64 {
	return atomic.LoadInt64(&h.events)
}

func (h *serialHarness) eventually(description string, condition func() bool) {
	h.t.Helper()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}

		time.Sleep(5 * time.Millisecond)
	}

	open, opens, selfBusy, maxOpen, listCalls := h.env.snapshot()
	h.t.Fatalf("timed out waiting for: %s (open=%v opens=%v selfBusy=%d maxOpen=%d listCalls=%d events=%d)",
		description, open, opens, selfBusy, maxOpen, listCalls, h.eventCount())
}

// waits until the given port is the only open one and a full set of slider values went through it
func (h *serialHarness) waitConnected(port string, minEvents int64) {
	h.t.Helper()

	h.eventually("connected to "+port, func() bool {
		open, _, _, _, _ := h.env.snapshot()
		return len(open) == 1 && open[0] == port && h.eventCount() >= minEvents
	})
}

// the invariants the connection manager exists for: deej never fights itself over a port
func (h *serialHarness) assertNoOverlap() {
	h.t.Helper()

	_, _, selfBusy, maxOpen, _ := h.env.snapshot()
	if selfBusy != 0 {
		h.t.Errorf("deej tried to open a port it already had open %d time(s)", selfBusy)
	}

	if maxOpen > 1 {
		h.t.Errorf("deej had %d ports open at the same time", maxOpen)
	}
}

func (h *serialHarness) assertOpens(port string, expected int) {
	h.t.Helper()

	_, opens, _, _, _ := h.env.snapshot()
	if opens[port] != expected {
		h.t.Errorf("expected %d open(s) of %s, got %d (opens=%v)", expected, port, opens[port], opens)
	}
}

func TestSerialAutoDetectReusesProbedConnection(t *testing.T) {
	h := newSerialHarness(t, "COM4", true)
	h.env.plug("COM3", "silent")
	h.env.plug("COM5", "arduino")

	if err := h.sio.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}

	h.waitConnected("COM5", fakeSliderCount)

	// the port that answered the probe is used as is: reopening it would reset the Arduino again
	h.assertOpens("COM5", 1)
	h.assertNoOverlap()

	h.eventually("search and connected notifications", func() bool {
		return h.notifier.count("Buscando Arduino deej") == 1 && h.notifier.count("Arduino conectado") == 1
	})

	if h.config.ConnectionInfo.COMPort != "COM4" {
		t.Errorf("the detected port must not overwrite the configured one, got %s", h.config.ConnectionInfo.COMPort)
	}
}

func TestSerialConfigReloadWithSameSettingsKeepsConnection(t *testing.T) {
	h := newSerialHarness(t, "COM4", true)
	h.env.plug("COM5", "arduino")

	if err := h.sio.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}

	h.waitConnected("COM5", fakeSliderCount)

	// still says COM4 while we're connected on COM5: that's not a change
	h.config.onConfigReloaded()

	// the reload re-emits every slider value through the same connection
	h.waitConnected("COM5", 2*fakeSliderCount)
	time.Sleep(50 * time.Millisecond)

	h.assertOpens("COM5", 1)
	h.assertNoOverlap()

	if got := h.notifier.count("Buscando Arduino deej"); got != 1 {
		t.Errorf("expected a single search notification, got %d", got)
	}
}

func TestSerialConfigReloadWithNewPortReconnects(t *testing.T) {
	h := newSerialHarness(t, "COM4", true)
	h.env.plug("COM5", "arduino")
	h.env.plug("COM7", "arduino")

	if err := h.sio.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}

	h.waitConnected("COM5", fakeSliderCount)

	h.config.ConnectionInfo.COMPort = "COM7"
	h.config.onConfigReloaded()

	h.waitConnected("COM7", 2*fakeSliderCount)
	h.assertOpens("COM7", 1)
	h.assertNoOverlap()
}

func TestSerialRepeatedRefreshNeverOverlaps(t *testing.T) {
	h := newSerialHarness(t, "COM4", true)
	h.env.plug("COM5", "arduino")

	if err := h.sio.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}

	h.waitConnected("COM5", fakeSliderCount)

	for i := 0; i < 5; i++ {
		h.sio.Refresh()
	}

	h.eventually("reconnected after refresh", func() bool {
		_, opens, _, _, _ := h.env.snapshot()
		return opens["COM5"] >= 2
	})

	h.waitConnected("COM5", 2*fakeSliderCount)
	time.Sleep(50 * time.Millisecond)

	// repeated requests coalesce: at most the one being handled plus one pending
	_, opens, _, _, _ := h.env.snapshot()
	if opens["COM5"] > 3 {
		t.Errorf("expected refreshes to coalesce, got %d opens", opens["COM5"])
	}

	h.assertNoOverlap()
}

func TestSerialReconnectsAfterUnplug(t *testing.T) {
	h := newSerialHarness(t, "COM4", true)
	h.env.plug("COM5", "arduino")

	if err := h.sio.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}

	h.waitConnected("COM5", fakeSliderCount)

	h.env.unplug("COM5")
	h.eventually("port released after unplug", func() bool {
		open, _, _, _, _ := h.env.snapshot()
		return len(open) == 0
	})

	// let it search for a while with nothing plugged in
	_, _, _, _, listCallsBefore := h.env.snapshot()
	h.eventually("searching while unplugged", func() bool {
		_, _, _, _, listCalls := h.env.snapshot()
		return listCalls >= listCallsBefore+3
	})

	h.env.plug("COM5", "arduino")
	h.waitConnected("COM5", 2*fakeSliderCount)

	h.assertOpens("COM5", 2)
	h.assertNoOverlap()
}

func TestSerialStopDuringSearch(t *testing.T) {
	h := newSerialHarness(t, "COM4", true)

	if err := h.sio.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}

	h.eventually("search running", func() bool {
		_, _, _, _, listCalls := h.env.snapshot()
		return listCalls >= 2
	})

	started := time.Now()
	h.sio.Stop()

	if elapsed := time.Since(started); elapsed > 500*time.Millisecond {
		t.Errorf("stop took %v", elapsed)
	}

	select {
	case <-h.sio.managerDone:
	default:
		t.Fatal("connection manager still running after Stop")
	}

	// nothing keeps searching after stop
	_, _, _, _, listCallsAfterStop := h.env.snapshot()
	time.Sleep(50 * time.Millisecond)

	if _, _, _, _, listCalls := h.env.snapshot(); listCalls != listCallsAfterStop {
		t.Errorf("ports were still listed after stop (%d -> %d)", listCallsAfterStop, listCalls)
	}

	if err := h.sio.Start(); !errors.Is(err, errSerialAlreadyStarted) {
		t.Errorf("expected starting twice to fail with errSerialAlreadyStarted, got %v", err)
	}
}

func TestSerialStopReleasesPort(t *testing.T) {
	h := newSerialHarness(t, "COM4", true)
	h.env.plug("COM5", "arduino")

	if err := h.sio.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}

	h.waitConnected("COM5", fakeSliderCount)
	h.sio.Stop()

	if open, _, _, _, _ := h.env.snapshot(); len(open) != 0 {
		t.Errorf("ports still open after stop: %v", open)
	}

	// stopping twice is fine
	h.sio.Stop()
}

func TestSerialWithoutAutoDetectReportsPortErrors(t *testing.T) {
	missing := newSerialHarness(t, "COM4", false)

	if err := missing.sio.Start(); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("expected a missing port to fail with os.ErrNotExist, got %v", err)
	}

	busy := newSerialHarness(t, "COM4", false)
	busy.env.plug("COM4", "arduino")
	busy.env.busy["COM4"] = true

	if err := busy.sio.Start(); !errors.Is(err, os.ErrPermission) {
		t.Errorf("expected a busy port to fail with os.ErrPermission, got %v", err)
	}

	_, _, _, _, listCalls := busy.env.snapshot()
	if listCalls != 0 {
		t.Errorf("ports must not be searched with auto-detect off, got %d list calls", listCalls)
	}
}

func TestSerialWithoutAutoDetectRetriesConfiguredPort(t *testing.T) {
	h := newSerialHarness(t, "COM4", false)
	h.env.plug("COM4", "arduino")

	if err := h.sio.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}

	h.waitConnected("COM4", fakeSliderCount)

	h.env.unplug("COM4")
	time.Sleep(100 * time.Millisecond)

	h.env.plug("COM4", "arduino")
	h.waitConnected("COM4", 2*fakeSliderCount)

	h.assertOpens("COM4", 2)
	h.assertNoOverlap()

	_, _, _, _, listCalls := h.env.snapshot()
	if listCalls != 0 {
		t.Errorf("ports must not be searched with auto-detect off, got %d list calls", listCalls)
	}

	if got := h.notifier.count("Buscando Arduino deej"); got != 0 {
		t.Errorf("no search notification expected with auto-detect off, got %d", got)
	}
}

func TestSerialReconnectGoesBackToTheLastPort(t *testing.T) {
	h := newSerialHarness(t, "COM4", true)
	h.env.plug("COM4", "silent") // the configured port belongs to some other device
	h.env.plug("COM5", "arduino")

	if err := h.sio.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}

	h.waitConnected("COM5", fakeSliderCount)
	h.eventually("search and connected notifications", func() bool {
		return h.notifier.count("Buscando Arduino deej") == 1 && h.notifier.count("Arduino conectado") == 1
	})

	// the configured port was tried once, and not probed again right away by the search
	h.assertOpens("COM4", 1)

	// a refresh goes straight back to the port the Arduino was found on...
	h.sio.Refresh()
	h.eventually("reconnected after refresh", func() bool { return h.opensOf("COM5") == 2 })
	h.waitConnected("COM5", 2*fakeSliderCount)

	// ... and so does a read error while the Arduino stays plugged in
	h.env.glitch("COM5")
	h.eventually("reconnected after read error", func() bool { return h.opensOf("COM5") == 3 })
	h.waitConnected("COM5", 3*fakeSliderCount)

	time.Sleep(50 * time.Millisecond)

	// without opening (and resetting) the other device or telling the user we're searching
	h.assertOpens("COM4", 1)
	h.assertNoOverlap()

	if got := h.notifier.count("Buscando Arduino deej"); got != 1 {
		t.Errorf("expected no new search notification, got %d in total", got)
	}

	if got := h.notifier.count("Arduino conectado"); got != 1 {
		t.Errorf("expected no new connected notification, got %d in total", got)
	}
}

func TestSerialSearchNotificationOncePerDisconnection(t *testing.T) {
	h := newSerialHarness(t, "COM4", true)

	if err := h.sio.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}

	h.eventually("searching", func() bool {
		_, _, _, _, listCalls := h.env.snapshot()
		return listCalls >= 2
	})

	// renewing the search doesn't tell the user again
	h.sio.Refresh()
	h.eventually("searching again", func() bool {
		_, _, _, _, listCalls := h.env.snapshot()
		return listCalls >= 5
	})

	h.env.plug("COM5", "arduino")
	h.waitConnected("COM5", fakeSliderCount)

	h.eventually("connected notification", func() bool { return h.notifier.count("Arduino conectado") == 1 })

	if got := h.notifier.count("Buscando Arduino deej"); got != 1 {
		t.Errorf("expected a single search notification, got %d", got)
	}
}

func TestSerialStopAndRefreshInterruptAProbe(t *testing.T) {
	h := newSerialHarness(t, "COM4", true)

	// longer than this test waits: only cancelling can end these probes in time
	h.sio.timings.validationTimeout = 2 * time.Second
	h.env.plug("COM3", "silent")

	if err := h.sio.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}

	probing := func(opens int) func() bool {
		return func() bool {
			open := h.openNow()
			return len(open) == 1 && open[0] == "COM3" && h.opensOf("COM3") == opens
		}
	}

	h.eventually("probing COM3", probing(1))

	started := time.Now()
	h.sio.Refresh()
	h.eventually("probing COM3 again", probing(2))

	if elapsed := time.Since(started); elapsed > 500*time.Millisecond {
		t.Errorf("refresh during a probe took %v", elapsed)
	}

	started = time.Now()
	h.sio.Stop()

	if elapsed := time.Since(started); elapsed > 500*time.Millisecond {
		t.Errorf("stop during a probe took %v", elapsed)
	}

	if open := h.openNow(); len(open) != 0 {
		t.Errorf("probed port still open after stop: %v", open)
	}

	h.assertNoOverlap()
}

func TestSerialProbesOtherDevicesWithBackoff(t *testing.T) {
	h := newSerialHarness(t, "COM4", true)
	h.sio.timings.validationTimeout = 20 * time.Millisecond
	h.sio.timings.probeBackoffMin = 200 * time.Millisecond
	h.sio.timings.probeBackoffMax = 400 * time.Millisecond
	h.env.plug("COM3", "silent")

	if err := h.sio.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}

	// every probe resets the device, so one that isn't a deej Arduino is left alone for a while
	time.Sleep(time.Second)

	probes := h.opensOf("COM3")
	if probes > 5 {
		t.Errorf("a port that isn't a deej Arduino was probed %d times in 1s", probes)
	}

	// right after a probe the next one is ~400ms away, but a port showing up is probed at once
	h.eventually("next probe", func() bool { return h.opensOf("COM3") > probes })

	started := time.Now()
	h.env.plug("COM5", "arduino")
	h.waitConnected("COM5", fakeSliderCount)

	if elapsed := time.Since(started); elapsed > 250*time.Millisecond {
		t.Errorf("a newly plugged port waited %v to be probed", elapsed)
	}
}

func TestSerialListPortsErrorsWarnOnce(t *testing.T) {
	h := newSerialHarness(t, "COM4", true)
	logs := h.observeLogs()

	failing := int32(1)
	h.sio.listPorts = func() ([]string, error) {
		ports, err := h.env.listPorts()
		if atomic.LoadInt32(&failing) == 1 {
			return nil, errors.New("registry key not readable")
		}

		return ports, err
	}

	if err := h.sio.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}

	h.eventually("listing failed for a while", func() bool {
		_, _, _, _, listCalls := h.env.snapshot()
		return listCalls >= 10
	})

	atomic.StoreInt32(&failing, 0)
	h.env.plug("COM5", "arduino")
	h.waitConnected("COM5", fakeSliderCount)

	if got := logs.FilterMessage("Failed to list serial ports, will keep trying").Len(); got != 1 {
		t.Errorf("expected a single warning for failing port listing, got %d", got)
	}

	if got := logs.FilterMessage("Listing serial ports works again").Len(); got != 1 {
		t.Errorf("expected the recovery to be logged once, got %d", got)
	}
}

func TestSerialSessionEndsEvenIfClosingDoesNotInterruptReads(t *testing.T) {
	h := newSerialHarness(t, "COM4", false)
	h.env.closeKeepsReadsBlocked = true // like on linux
	h.env.plug("COM4", "mute")
	h.env.plug("COM6", "arduino")

	if err := h.sio.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}

	h.eventually("COM4 open", func() bool {
		open := h.openNow()
		return len(open) == 1 && open[0] == "COM4"
	})

	// the read pending on COM4 never returns, which must not keep the new port from being used
	h.config.ConnectionInfo.COMPort = "COM6"
	h.config.onConfigReloaded()

	h.waitConnected("COM6", fakeSliderCount)
	h.assertNoOverlap()
}

func TestSerialPortWithoutSliderDataCountsAsFailure(t *testing.T) {
	h := newSerialHarness(t, "COM4", false)
	logs := h.observeLogs()
	h.env.plug("COM4", "mute")

	if err := h.sio.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}

	// a port that opens but fails before sending any slider values isn't a connection: it must back
	// off like any other failure instead of being retried right away (and warned about) forever
	for i := 0; i < 5; i++ {
		opened := h.opensOf("COM4")
		h.env.glitch("COM4")
		h.eventually("port reopened", func() bool { return h.opensOf("COM4") > opened })
	}

	if got := logs.FilterMessage("Lost connection to Arduino, reconnecting").Len(); got != 0 {
		t.Errorf("a port that never sent slider values was reported as a lost connection %d time(s)", got)
	}

	if got := logs.FilterMessage("Failed to connect to Arduino, will keep retrying").Len(); got != 1 {
		t.Errorf("expected a single warning for the failing port, got %d", got)
	}
}

func TestSerialRefreshWaitsForAHangingOpen(t *testing.T) {
	h := newSerialHarness(t, "COM4", true)
	logs := h.observeLogs()
	h.env.plug("COM3", "silent")
	h.env.plug("COM5", "arduino")
	h.env.openDelay["COM3"] = 1200 * time.Millisecond // longer than stopTimeout

	if err := h.sio.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}

	h.eventually("opening COM3", func() bool { return h.env.attempts("COM3") == 1 })

	// the new session can't start before the hanging one let go of its port
	h.sio.Refresh()
	h.waitConnected("COM5", fakeSliderCount)
	h.assertNoOverlap()

	if got := logs.FilterMessage("Serial session is taking long to end, still waiting").Len(); got == 0 {
		t.Error("expected a warning while waiting for the hanging session")
	}
}

func TestSerialStopGivesUpOnAHangingOpen(t *testing.T) {
	h := newSerialHarness(t, "COM4", true)
	h.observeLogs()
	h.env.plug("COM3", "silent")
	h.env.openDelay["COM3"] = 1500 * time.Millisecond

	if err := h.sio.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}

	h.eventually("opening COM3", func() bool { return h.env.attempts("COM3") == 1 })

	started := time.Now()
	h.sio.Stop()

	// stop doesn't wait for the open to complete, deej is quitting
	elapsed := time.Since(started)
	if elapsed < fastSerialTimings.stopTimeout-200*time.Millisecond || elapsed > fastSerialTimings.stopTimeout+400*time.Millisecond {
		t.Errorf("expected stop to give up after ~%v, took %v", fastSerialTimings.stopTimeout, elapsed)
	}

	// once the open completes, the abandoned session closes the port right away
	h.eventually("port closed after the hanging open", func() bool {
		return h.opensOf("COM3") == 1 && len(h.openNow()) == 0
	})
}

func TestSerialNothingRunsAfterStop(t *testing.T) {
	h := newSerialHarness(t, "COM4", true)
	h.env.plug("COM5", "arduino")

	if err := h.sio.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}

	h.waitConnected("COM5", fakeSliderCount)

	h.env.unplug("COM5")
	_, _, _, _, listCallsBefore := h.env.snapshot()
	h.eventually("searching while unplugged", func() bool {
		_, _, _, _, listCalls := h.env.snapshot()
		return listCalls >= listCallsBefore+3
	})

	// what used to leave a search running: a refresh and a reload racing with stop
	h.sio.Refresh()
	h.config.onConfigReloaded()
	h.sio.Stop()

	_, opensAtStop, _, _, listCallsAtStop := h.env.snapshot()

	h.env.plug("COM5", "arduino")
	time.Sleep(200 * time.Millisecond)

	open, opens, _, _, listCalls := h.env.snapshot()
	if listCalls != listCallsAtStop {
		t.Errorf("ports were still listed after stop (%d -> %d)", listCallsAtStop, listCalls)
	}

	if opens["COM5"] != opensAtStop["COM5"] {
		t.Errorf("COM5 was opened after stop (%d -> %d)", opensAtStop["COM5"], opens["COM5"])
	}

	if len(open) != 0 {
		t.Errorf("ports open after stop: %v", open)
	}

	h.assertNoOverlap()
}

func TestConfigReloadConsumersNeverBlock(t *testing.T) {
	cc := &CanonicalConfig{logger: zaptest.NewLogger(t).Sugar()}
	consumer := cc.SubscribeToChanges()

	done := make(chan struct{})
	go func() {
		cc.onConfigReloaded()
		cc.onConfigReloaded()
		cc.onConfigReloaded()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("onConfigReloaded blocked on a consumer that isn't reading")
	}

	// the pending reloads coalesce into one
	<-consumer
	select {
	case <-consumer:
		t.Error("expected reloads to coalesce into a single pending notification")
	default:
	}
}

// inTempConfigDir runs the test from an empty directory, where deej looks for config.yaml, and
// returns a function that writes config.yaml there
func inTempConfigDir(t *testing.T) func(contents string) {
	dir, err := ioutil.TempDir("", "deej-config-test")
	if err != nil {
		t.Fatalf("create temp dir: %v", err)
	}

	previousDir, err := os.Getwd()
	if err != nil {
		t.Fatalf("get working dir: %v", err)
	}

	if err := os.Chdir(dir); err != nil {
		t.Fatalf("chdir: %v", err)
	}

	t.Cleanup(func() {
		os.Chdir(previousDir)
		os.RemoveAll(dir)
	})

	return func(contents string) {
		if err := ioutil.WriteFile(userConfigFilepath, []byte(contents), 0644); err != nil {
			t.Fatalf("write config: %v", err)
		}
	}
}

func TestConfigFileEventsOnlyReloadOnChanges(t *testing.T) {
	write := inTempConfigDir(t)
	write("slider_mapping:\n  0: master\ncom_port: COM4\n")

	notifier := &recordingNotifier{}
	cc, err := NewConfig(zaptest.NewLogger(t).Sugar(), notifier)
	if err != nil {
		t.Fatalf("create config: %v", err)
	}

	if err := cc.Load(); err != nil {
		t.Fatalf("load: %v", err)
	}

	consumer := cc.SubscribeToChanges()
	reloads := 0
	expectReloads := func(expected int, port string, situation string) {
		t.Helper()

		select {
		case <-consumer:
			reloads++
		default:
		}

		if reloads != expected {
			t.Errorf("%s: expected %d reload(s) sent to consumers, got %d", situation, expected, reloads)
		}

		if got := notifier.count("Configuration reloaded!"); got != expected {
			t.Errorf("%s: expected %d reload notification(s), got %d", situation, expected, got)
		}

		if cc.ConnectionInfo.COMPort != port {
			t.Errorf("%s: expected port %s, got %s", situation, port, cc.ConnectionInfo.COMPort)
		}
	}

	event := func(op fsnotify.Op) fsnotify.Event {
		return fsnotify.Event{Name: userConfigFilepath, Op: op}
	}

	// on windows, reading the file is reported as a write
	cc.handleUserConfigEvent(event(fsnotify.Write), 0)
	expectReloads(0, "COM4", "write without changes")

	// events other than writes and creates are ignored, even if the contents changed
	write("slider_mapping:\n  0: master\ncom_port: COM7\n")
	cc.handleUserConfigEvent(event(fsnotify.Chmod), 0)
	expectReloads(0, "COM4", "chmod")

	// editors that save by replacing the file produce a create
	cc.handleUserConfigEvent(event(fsnotify.Create), 0)
	expectReloads(1, "COM7", "create with new contents")

	// editors that write twice: the second write changes nothing
	cc.handleUserConfigEvent(event(fsnotify.Write), 0)
	expectReloads(1, "COM7", "repeated write")
}

func TestConfigContentHashIgnoresUntouchedFile(t *testing.T) {
	write := inTempConfigDir(t)
	write("slider_mapping:\n  0: master\ncom_port: COM4\n")

	cc, err := NewConfig(zaptest.NewLogger(t).Sugar(), &recordingNotifier{})
	if err != nil {
		t.Fatalf("create config: %v", err)
	}

	if cc.userConfigUnchanged() {
		t.Error("nothing was loaded yet, the file can't count as unchanged")
	}

	if err := cc.Load(); err != nil {
		t.Fatalf("load: %v", err)
	}

	if !cc.userConfigUnchanged() {
		t.Error("a file that wasn't written to must count as unchanged")
	}

	write("slider_mapping:\n  0: master\ncom_port: COM7\n")
	if cc.userConfigUnchanged() {
		t.Error("new contents must count as a change")
	}

	if err := cc.Load(); err != nil {
		t.Fatalf("reload: %v", err)
	}

	if cc.ConnectionInfo.COMPort != "COM7" {
		t.Errorf("expected the reloaded port, got %s", cc.ConnectionInfo.COMPort)
	}

	// invalid contents are remembered too, so they aren't re-reported on every event
	write("slider_mapping: [\n")
	if err := cc.Load(); err == nil {
		t.Fatal("expected invalid yaml to fail loading")
	}

	if !cc.userConfigUnchanged() {
		t.Error("the last load attempt's contents must count as unchanged even if invalid")
	}

	if !strings.Contains(cc.ConnectionInfo.COMPort, "COM7") {
		t.Errorf("a failed reload must keep the previous values, got %s", cc.ConnectionInfo.COMPort)
	}
}
