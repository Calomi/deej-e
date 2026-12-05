package deej

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jacobsa/go-serial/serial"
	"go.uber.org/zap"

	"github.com/omriharel/deej/pkg/deej/util"
)

// SerialIO provides a deej-aware abstraction layer to managing serial I/O.
//
// A single connection manager goroutine owns the serial port. Start, Stop, Refresh and
// config reloads only send signals to it, so there is never more than one connection
// attempt, search or reader alive at the same time. Each attempt ("session") runs with
// its own context: cancelling it closes that session's port and nothing else.
type SerialIO struct {
	deej   *Deej
	logger *zap.SugaredLogger

	timings   serialTimings
	openPort  func(portName string, baudRate int) (io.ReadWriteCloser, error)
	listPorts func() ([]string, error)

	// serial ports can only be enumerated on windows (see util.ListAvailableCOMPorts),
	// so auto-detection is only available there
	canListPorts bool

	// lifecycle, guarded by lifecycleLock
	lifecycleLock sync.Mutex
	stopOnce      sync.Once
	managerDone   chan struct{} // closed when the connection manager exits, nil until started

	// signals handled by the connection manager
	reconnectChannel chan struct{} // buffered (1): repeated requests coalesce
	configChannel    chan struct{} // buffered (1): repeated reloads coalesce
	stopChannel      chan struct{} // closed by Stop

	// set from any goroutine: the next line read re-emits move events for all sliders
	resyncRequested int32

	// only touched by the active session's goroutine, or by the manager while no session runs.
	// sessions never overlap, the manager waits for one to finish before starting the next
	preferredPort              string // the port the Arduino was last connected on
	searchNotified             bool   // the user was told we're searching, and not yet that we found it
	lastKnownNumSliders        int
	currentSliderPercentValues []float32
	stableCount                []float32
	oneLastSeen                []float32
	secondLastSeen             []float32

	sliderMoveConsumers []chan SliderMoveEvent
}

// SliderMoveEvent represents a single slider move captured by deej
type SliderMoveEvent struct {
	SliderID     int
	PercentValue float32
}

type serialTimings struct {
	// how long to wait for a deej-formatted line after opening a port while auto-detecting.
	// opening the port resets most Arduino boards (DTR) and the bootloader needs ~1.7s
	validationTimeout time.Duration

	// how often the list of serial ports is read while searching for the Arduino
	searchInterval time.Duration

	// ports that were already probed without success are only probed again after this
	// backoff, unless the list of ports changes (e.g. the Arduino gets plugged in)
	probeBackoffMin time.Duration
	probeBackoffMax time.Duration

	// delay before a new session after the previous one ended (connection lost, or the
	// configured port failed while auto-detect is off). doubles on consecutive failures
	retryDelayMin time.Duration
	retryDelayMax time.Duration

	// how long Stop waits for the port to be released
	stopTimeout time.Duration

	// how long to wait, after closing a port, for its reader goroutine to exit. windows hands the
	// same handle value to the next port opened, so a late read must not happen after that. on linux
	// closing a port doesn't interrupt a pending read, so for a silent port this wait runs out
	readerExitTimeout time.Duration

	// delay before re-emitting all slider values after a config reload, so the session map
	// can re-acquire its sessions first
	resyncDelay time.Duration
}

// opening a missing port fails within milliseconds, so the longest waits are kept short enough
// for a replugged Arduino to be picked up again quickly
var defaultSerialTimings = serialTimings{
	validationTimeout: 3 * time.Second,
	searchInterval:    2 * time.Second,
	probeBackoffMin:   2 * time.Second,
	probeBackoffMax:   5 * time.Second,
	retryDelayMin:     1 * time.Second,
	retryDelayMax:     5 * time.Second,
	stopTimeout:       3 * time.Second,
	readerExitTimeout: 500 * time.Millisecond,
	resyncDelay:       50 * time.Millisecond,
}

var (
	errSerialAlreadyStarted = errors.New("serial: already started")
	errSerialStopped        = errors.New("serial: stopped")
)

// connection settings taken from the config. compared on every config reload to decide
// whether the current connection has to be renewed
type serialParams struct {
	port       string
	baudRate   int
	autoDetect bool
}

// an open serial port. a single reader goroutine reads it line by line, so whoever uses the
// connection can stop waiting for data (cancellation, timeouts) without depending on a pending
// read being interrupted
type serialConn struct {
	port   string
	rwc    io.ReadWriteCloser
	logger *zap.SugaredLogger

	lines      chan serialLineReadResult // unbuffered: the reader never reads ahead of its consumer
	closed     chan struct{}             // closed by close
	readerDone chan struct{}             // closed when the reader goroutine has exited
	closeOnce  sync.Once
}

// one connection attempt plus, if it succeeds, the reading of that connection
type serialSession struct {
	cancel context.CancelFunc
	result chan serialSessionResult // buffered (1)
	done   chan struct{}            // closed when the session goroutine has exited and its port is closed
}

type serialSessionResult struct {
	connected bool // valid deej data came through during this session
	err       error
}

type serialLineReadResult struct {
	line string
	err  error
}

// NewSerialIO creates a SerialIO instance that uses the provided deej
// instance's connection info to establish communications with the arduino chip
func NewSerialIO(deej *Deej, logger *zap.SugaredLogger) (*SerialIO, error) {
	logger = logger.Named("serial")

	sio := &SerialIO{
		deej:                deej,
		logger:              logger,
		timings:             defaultSerialTimings,
		openPort:            openSerialPort,
		canListPorts:        runtime.GOOS == "windows",
		reconnectChannel:    make(chan struct{}, 1),
		configChannel:       make(chan struct{}, 1),
		stopChannel:         make(chan struct{}),
		sliderMoveConsumers: []chan SliderMoveEvent{},
	}

	sio.listPorts = func() ([]string, error) {
		return util.ListAvailableCOMPorts(sio.logger)
	}

	logger.Debug("Created serial i/o instance")

	// respond to config changes
	sio.setupOnConfigReload()

	return sio, nil
}

// Start connects to the arduino chip in the background and keeps the connection alive.
// When auto-detect is off, the configured port is opened before returning so that a wrong
// or busy port can be reported to the user right away
func (sio *SerialIO) Start() error {
	sio.lifecycleLock.Lock()
	defer sio.lifecycleLock.Unlock()

	if sio.managerDone != nil {
		sio.logger.Warn("Already started, can't start another connection manager")
		return errSerialAlreadyStarted
	}

	if sio.stopping() {
		return errSerialStopped
	}

	params := sio.currentParams()
	if sio.deej.config.AutoDetectArduino && !params.autoDetect {
		sio.logger.Warnw("Arduino auto-detection isn't supported on this platform, using the configured port only",
			"platform", runtime.GOOS,
			"comPort", params.port)
	}

	var first *serialConn
	if !params.autoDetect {
		conn, err := sio.connect(context.Background(), params.port, params.baudRate, false)
		if err != nil {
			sio.logger.Warnw("Failed to connect to configured port", "comPort", params.port, "error", err)
			return err
		}

		first = conn
	}

	sio.managerDone = make(chan struct{})
	go sio.manage(params, first, sio.managerDone)

	return nil
}

// Stop shuts down the serial connection (or an ongoing search) and waits for the port to be released
func (sio *SerialIO) Stop() {
	sio.lifecycleLock.Lock()
	sio.stopOnce.Do(func() { close(sio.stopChannel) })
	done := sio.managerDone
	sio.lifecycleLock.Unlock()

	if done == nil {
		sio.logger.Debug("Not started, nothing to stop")
		return
	}

	sio.logger.Debug("Shutting down serial connection")

	select {
	case <-done:
		sio.logger.Debug("Serial connection shut down")
	case <-time.After(sio.timings.stopTimeout):
		sio.logger.Warnw("Timed out waiting for the serial connection to shut down", "timeout", sio.timings.stopTimeout)
	}
}

// Refresh drops the current connection (or search) and connects again. It only signals the
// connection manager, so it never blocks the caller
func (sio *SerialIO) Refresh() {
	select {
	case sio.reconnectChannel <- struct{}{}:
	default:
		sio.logger.Debug("Serial refresh already pending")
	}
}

// SubscribeToSliderMoveEvents returns an unbuffered channel that receives
// a sliderMoveEvent struct every time a slider moves
func (sio *SerialIO) SubscribeToSliderMoveEvents() chan SliderMoveEvent {
	ch := make(chan SliderMoveEvent)
	sio.sliderMoveConsumers = append(sio.sliderMoveConsumers, ch)

	return ch
}

func (sio *SerialIO) setupOnConfigReload() {
	configReloadedChannel := sio.deej.config.SubscribeToChanges()

	go func() {
		for range configReloadedChannel {

			// make any config reload re-emit all slider values, to ensure process volumes are being re-set.
			// this needs to happen after a small delay, because the session map will also re-acquire sessions
			// whenever the config file is reloaded, and we don't want it to receive these move events while the map
			// is still cleared. this is kind of ugly, but shouldn't cause any issues
			time.AfterFunc(sio.timings.resyncDelay, func() {
				atomic.StoreInt32(&sio.resyncRequested, 1)
			})

			// let the connection manager decide whether the connection settings actually changed
			select {
			case sio.configChannel <- struct{}{}:
			default:
			}
		}
	}()
}

func (sio *SerialIO) currentParams() serialParams {
	return serialParams{
		port:       sio.deej.config.ConnectionInfo.COMPort,
		baudRate:   sio.deej.config.ConnectionInfo.BaudRate,
		autoDetect: sio.deej.config.AutoDetectArduino && sio.canListPorts,
	}
}

// manage is the connection manager: the only goroutine that starts or stops sessions
func (sio *SerialIO) manage(params serialParams, first *serialConn, done chan struct{}) {
	defer close(done)

	// a refresh requested before we started has nothing to refresh
	select {
	case <-sio.reconnectChannel:
	default:
	}

	var session *serialSession
	if sio.stopping() {
		if first != nil {
			first.release(sio.timings.readerExitTimeout)
		}
	} else {
		session = sio.startSession(params, first)
	}

	retryDelay := sio.timings.retryDelayMin
	failures := 0

	var retryTimer *time.Timer
	var retryChannel <-chan time.Time

	cancelRetry := func() {
		if retryTimer != nil {
			retryTimer.Stop()
		}

		retryTimer = nil
		retryChannel = nil
	}

	// stops the current session (if any) and starts a new one right away. forgetPort drops the
	// port the Arduino was last found on, so that a newly configured port is tried first.
	// returns false if Stop was called meanwhile
	restart := func(forgetPort bool) bool {
		cancelRetry()

		if session != nil {
			sio.endSession(session, false)
			session = nil
		}

		if sio.stopping() {
			return false
		}

		// no session is running, so the session state is ours to touch
		if forgetPort {
			sio.preferredPort = ""
		}

		retryDelay = sio.timings.retryDelayMin
		failures = 0
		session = sio.startSession(params, nil)

		return true
	}

	for {
		var sessionResults <-chan serialSessionResult
		if session != nil {
			sessionResults = session.result
		}

		select {
		case <-sio.stopChannel:
			cancelRetry()

			if session != nil {
				sio.endSession(session, true)
			}

			sio.logger.Debug("Connection manager stopped")
			return

		case <-sio.reconnectChannel:
			sio.logger.Info("Renewing Arduino connection on request")

			if !restart(false) {
				return
			}

		case <-sio.configChannel:
			newParams := sio.currentParams()
			if newParams == params {
				sio.logger.Debug("Connection settings unchanged after config reload, keeping current connection")
				continue
			}

			sio.logger.Infow("Connection settings changed, renewing Arduino connection",
				"oldComPort", params.port,
				"newComPort", newParams.port,
				"oldBaudRate", params.baudRate,
				"newBaudRate", newParams.baudRate,
				"oldAutoDetect", params.autoDetect,
				"newAutoDetect", newParams.autoDetect)

			portChanged := newParams.port != params.port
			params = newParams

			if !restart(portChanged) {
				return
			}

		case result := <-sessionResults:
			<-session.done
			session = nil

			if result.connected {
				sio.logger.Warnw("Lost connection to Arduino, reconnecting", "error", result.err)
				retryDelay = sio.timings.retryDelayMin
				failures = 0
			} else {
				failures++

				// only the first failure in a row is worth a warning, the rest would just flood the log
				if failures == 1 {
					sio.logger.Warnw("Failed to connect to Arduino, will keep retrying",
						"comPort", params.port,
						"error", result.err)
				} else {
					sio.logger.Debugw("Still failing to connect to Arduino",
						"comPort", params.port,
						"attempt", failures,
						"error", result.err)
				}
			}

			retryTimer = time.NewTimer(retryDelay)
			retryChannel = retryTimer.C

			if !result.connected {
				retryDelay *= 2
				if retryDelay > sio.timings.retryDelayMax {
					retryDelay = sio.timings.retryDelayMax
				}
			}

		case <-retryChannel:
			retryTimer = nil
			retryChannel = nil

			// select picks at random when Stop and the retry are both ready: don't start a
			// session (which may open a port and reset the Arduino) while shutting down
			if sio.stopping() {
				continue
			}

			session = sio.startSession(params, nil)
		}
	}
}

func (sio *SerialIO) startSession(params serialParams, preopened *serialConn) *serialSession {
	ctx, cancel := context.WithCancel(context.Background())

	session := &serialSession{
		cancel: cancel,
		result: make(chan serialSessionResult, 1),
		done:   make(chan struct{}),
	}

	go func() {
		defer close(session.done)

		connected, err := sio.runSession(ctx, params, preopened)
		session.result <- serialSessionResult{connected: connected, err: err}
	}()

	return session
}

// endSession cancels a session and waits until its port is closed. a cancelled session only
// takes long to end if opening a port hangs (as it can for bluetooth serial ports). two sessions
// must never overlap, so unless we're shutting down it keeps waiting past stopTimeout (with a
// warning). when shutting down (or if Stop is called while waiting) it gives up after stopTimeout
func (sio *SerialIO) endSession(session *serialSession, shuttingDown bool) {
	session.cancel()

	stopChannel := sio.stopChannel
	if shuttingDown {
		stopChannel = nil
	}

	timeout := time.NewTimer(sio.timings.stopTimeout)
	defer func() { timeout.Stop() }()

	for {
		select {
		case <-session.done:
			return

		case <-timeout.C:
			if shuttingDown {
				sio.logger.Warnw("Timed out waiting for serial session to end", "timeout", sio.timings.stopTimeout)
				return
			}

			sio.logger.Warnw("Serial session is taking long to end, still waiting", "timeout", sio.timings.stopTimeout)
			timeout = time.NewTimer(sio.timings.stopTimeout)

		case <-stopChannel:
			shuttingDown = true
			stopChannel = nil

			timeout.Stop()
			timeout = time.NewTimer(sio.timings.stopTimeout)
		}
	}
}

func (sio *SerialIO) stopping() bool {
	select {
	case <-sio.stopChannel:
		return true
	default:
		return false
	}
}

// runSession connects (unless given an open connection) and reads lines until the connection
// fails or the session is cancelled. it returns whether valid deej data came through, so that a
// port that opens but never delivers anything counts as a failed attempt rather than a connection
func (sio *SerialIO) runSession(ctx context.Context, params serialParams, conn *serialConn) (bool, error) {
	if conn == nil {
		var err error

		conn, err = sio.establish(ctx, params)
		if err != nil {
			return false, err
		}
	}

	defer conn.release(sio.timings.readerExitTimeout)

	sio.preferredPort = conn.port
	conn.logger.Debugw("Serial port open, reading", "comPort", conn.port, "baudRate", params.baudRate)

	// a new connection always re-emits all slider values
	sio.lastKnownNumSliders = 0

	connected, err := sio.readLines(ctx, conn, params)
	if ctx.Err() != nil {
		conn.logger.Debug("Serial connection closed")
		return connected, ctx.Err()
	}

	return connected, err
}

// establish opens the configured port. with auto-detect on, it first tries the port the Arduino
// was last connected on (the configured one may be outdated), and if neither answers it searches
// all ports until a deej Arduino does (or the session is cancelled)
func (sio *SerialIO) establish(ctx context.Context, params serialParams) (*serialConn, error) {
	if !params.autoDetect {
		return sio.connect(ctx, params.port, params.baudRate, false)
	}

	knownPorts := []string{}
	if sio.preferredPort != "" && sio.preferredPort != params.port {
		knownPorts = append(knownPorts, sio.preferredPort)
	}

	knownPorts = append(knownPorts, params.port)

	var conn *serialConn
	var err error

	for _, port := range knownPorts {
		conn, err = sio.connect(ctx, port, params.baudRate, true)
		if err == nil {
			break
		}

		if ctx.Err() != nil {
			return nil, ctx.Err()
		}

		sio.logger.Debugw("Known port didn't answer", "comPort", port, "error", err)
	}

	if err != nil {
		sio.logger.Infow("Arduino not found on known ports, searching for deej Arduino",
			"configuredPort", params.port,
			"lastPort", sio.preferredPort,
			"error", err)

		// once per disconnection: a refresh or a config change while searching doesn't repeat it
		if !sio.searchNotified {
			sio.searchNotified = true
			sio.notifyAsync("Buscando Arduino deej", "Conecta el cable USB para continuar.")
		}

		conn, err = sio.search(ctx, params, knownPorts)
		if err != nil {
			return nil, err
		}

		sio.logger.Infow("Found deej Arduino", "comPort", conn.port)
	}

	if sio.searchNotified {
		sio.searchNotified = false
		sio.notifyAsync("Arduino conectado", fmt.Sprintf("Conectado en %s.", conn.port))
	}

	return conn, nil
}

// search probes every serial port until one sends deej-formatted lines. the probed connection
// is kept open and returned, so the Arduino isn't reset a second time by reopening the port.
// justTried are ports that failed right before searching: they're left out of the first round
func (sio *SerialIO) search(ctx context.Context, params serialParams, justTried []string) (*serialConn, error) {
	var lastProbed []string
	var nextProbe time.Time

	backoff := sio.timings.probeBackoffMin
	listFailing := false

	skip := map[string]bool{}
	for _, port := range justTried {
		skip[port] = true
	}

	for {
		ports, err := sio.listPorts()
		if err != nil {
			if !listFailing {
				sio.logger.Warnw("Failed to list serial ports, will keep trying", "error", err)
				listFailing = true
			}

			ports = nil
		} else if listFailing {
			sio.logger.Info("Listing serial ports works again")
			listFailing = false
		}

		if len(ports) == 0 {

			// once the Arduino shows up again, probe it right away
			lastProbed = nil
		} else {
			changed := !sameStrings(ports, lastProbed)

			if changed || !time.Now().Before(nextProbe) {
				if changed {
					backoff = sio.timings.probeBackoffMin
				}

				for _, port := range sio.probeOrder(ports) {
					if skip[port] {
						continue
					}

					conn, err := sio.connect(ctx, port, params.baudRate, true)
					if err == nil {
						return conn, nil
					}

					if ctx.Err() != nil {
						return nil, ctx.Err()
					}

					sio.logger.Debugw("Port isn't a deej Arduino", "comPort", port, "error", err)
				}

				lastProbed = ports
				nextProbe = time.Now().Add(backoff)

				backoff *= 2
				if backoff > sio.timings.probeBackoffMax {
					backoff = sio.timings.probeBackoffMax
				}
			}
		}

		// skipping only holds for the list read right after those ports failed. if they weren't
		// listed (e.g. unplugged), they must be probed as soon as they show up
		skip = nil

		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(sio.timings.searchInterval):
		}
	}
}

// probeOrder returns the ports with the last port that worked first
func (sio *SerialIO) probeOrder(ports []string) []string {
	ordered := make([]string, 0, len(ports))

	for _, port := range ports {
		if port == sio.preferredPort {
			ordered = append([]string{port}, ordered...)
		} else {
			ordered = append(ordered, port)
		}
	}

	return ordered
}

// connect opens a port and, if asked to, waits until it sends a deej-formatted line
func (sio *SerialIO) connect(ctx context.Context, portName string, baudRate int, validate bool) (*serialConn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	sio.logger.Debugw("Attempting serial connection",
		"comPort", portName,
		"baudRate", baudRate,
		"validate", validate)

	rwc, err := sio.openPort(portName, baudRate)
	if err != nil {
		return nil, fmt.Errorf("open serial port %s: %w", portName, err)
	}

	conn := newSerialConn(portName, rwc, sio.logger.Named(strings.ToLower(portName)))

	if validate {
		if err := sio.waitForDeejLine(ctx, conn); err != nil {
			conn.release(sio.timings.readerExitTimeout)
			return nil, fmt.Errorf("validate serial port %s: %w", portName, err)
		}
	}

	return conn, nil
}

func (sio *SerialIO) waitForDeejLine(ctx context.Context, conn *serialConn) error {
	timer := time.NewTimer(sio.timings.validationTimeout)
	defer timer.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()

		case <-timer.C:
			return errors.New("timed out waiting for deej serial data")

		case result := <-conn.lines:
			if result.err != nil {
				return fmt.Errorf("read validation line: %w", result.err)
			}

			if sio.deej.Verbose() {
				conn.logger.Debugw("Read validation line", "line", result.line)
			}

			if util.ExpectedLinePattern.MatchString(result.line) {
				return nil
			}

			conn.logger.Debugw("Ignoring non-deej serial line during validation", "line", result.line)
		}
	}
}

// readLines applies every line read until the connection fails or the session is cancelled.
// it reports whether at least one valid deej line came through
func (sio *SerialIO) readLines(ctx context.Context, conn *serialConn, params serialParams) (bool, error) {
	gotValidLine := false

	for {
		select {
		case <-ctx.Done():
			return gotValidLine, ctx.Err()

		case result := <-conn.lines:
			if result.err != nil {
				if sio.deej.Verbose() {
					conn.logger.Debugw("Failed to read line from serial", "error", result.err, "line", result.line)
				}

				return gotValidLine, fmt.Errorf("read line: %w", result.err)
			}

			// a line that arrived together with the cancellation must not be applied
			if err := ctx.Err(); err != nil {
				return gotValidLine, err
			}

			if sio.deej.Verbose() {
				conn.logger.Debugw("Read new line", "line", result.line)
			}

			if sio.handleLine(conn.logger, result.line) && !gotValidLine {
				gotValidLine = true
				conn.logger.Infow("Connected", "comPort", conn.port, "baudRate", params.baudRate)
			}
		}
	}
}

func (sio *SerialIO) notifyAsync(title string, message string) {

	// toasts take ~0.7s to show on windows, don't hold the connection up for that
	go sio.deej.notifier.Notify(title, message)
}

func newSerialConn(portName string, rwc io.ReadWriteCloser, logger *zap.SugaredLogger) *serialConn {
	conn := &serialConn{
		port:       portName,
		rwc:        rwc,
		logger:     logger,
		lines:      make(chan serialLineReadResult),
		closed:     make(chan struct{}),
		readerDone: make(chan struct{}),
	}

	go conn.readLoop()

	return conn
}

// readLoop is the only goroutine reading from the port. it hands over one line at a time and
// exits on the first read error, or once the port is closed
func (conn *serialConn) readLoop() {
	defer close(conn.readerDone)

	reader := bufio.NewReader(conn.rwc)

	for {
		line, err := reader.ReadString('\n')

		select {
		case conn.lines <- serialLineReadResult{line: line, err: err}:
		case <-conn.closed:
			return
		}

		if err != nil {
			return
		}
	}
}

// release closes the port and gives its reader goroutine a moment to exit. on windows closing
// the port aborts a pending read right away, but a read issued after the close would use the
// handle value of whatever port gets opened next, so nothing may be opened before the reader is gone
func (conn *serialConn) release(readerExitTimeout time.Duration) {
	conn.closeOnce.Do(func() {
		close(conn.closed)

		if err := conn.rwc.Close(); err != nil {
			conn.logger.Debugw("Failed to close serial port", "error", err)
		} else {
			conn.logger.Debug("Serial port closed")
		}
	})

	timer := time.NewTimer(readerExitTimeout)
	defer timer.Stop()

	select {
	case <-conn.readerDone:
	case <-timer.C:

		// expected on linux with a silent port: closing it doesn't interrupt the pending read.
		// there the file descriptor stays reserved until that read returns, so it can't be reused
		conn.logger.Debugw("Serial reader still blocked after closing the port", "timeout", readerExitTimeout)
	}
}

func openSerialPort(portName string, baudRate int) (io.ReadWriteCloser, error) {

	// set minimum read size according to platform (0 for windows, 1 for linux)
	// this prevents a rare bug on windows where serial reads get congested,
	// resulting in significant lag
	minimumReadSize := 0
	if util.Linux() {
		minimumReadSize = 1
	}

	return serial.Open(serial.OpenOptions{
		PortName:        portName,
		BaudRate:        uint(baudRate),
		DataBits:        8,
		StopBits:        1,
		MinimumReadSize: uint(minimumReadSize),
	})
}

func sameStrings(a []string, b []string) bool {
	if len(a) != len(b) {
		return false
	}

	sortedA := append([]string{}, a...)
	sortedB := append([]string{}, b...)
	sort.Strings(sortedA)
	sort.Strings(sortedB)

	for idx := range sortedA {
		if sortedA[idx] != sortedB[idx] {
			return false
		}
	}

	return true
}

// handleLine applies a line read from the Arduino, and reports whether it held valid slider values
func (sio *SerialIO) handleLine(logger *zap.SugaredLogger, line string) bool {

	// this function receives an unsanitized line which is guaranteed to end with LF,
	// but most lines will end with CRLF. it may also have garbage instead of
	// deej-formatted values, so we must check for that! just ignore bad ones
	if !util.ExpectedLinePattern.MatchString(line) {
		return false
	}

	// trim the suffix
	line = strings.TrimSuffix(line, "\r\n")

	// split on pipe (|), this gives a slice of numerical strings between "0" and "1023"
	splitLine := strings.Split(line, "|")
	numSliders := len(splitLine)

	// a config reload asks for all slider values to be sent again
	resync := atomic.SwapInt32(&sio.resyncRequested, 0) == 1

	// update our slider count, if needed - this will send slider move events for all
	if numSliders != sio.lastKnownNumSliders || resync {
		logger.Infow("Detected sliders", "amount", numSliders)
		sio.lastKnownNumSliders = numSliders
		sio.currentSliderPercentValues = make([]float32, numSliders)
		sio.stableCount = make([]float32, numSliders)
		sio.oneLastSeen = make([]float32, numSliders)
		sio.secondLastSeen = make([]float32, numSliders)

		// reset everything to be an impossible value to force the slider move event later
		for idx := range sio.currentSliderPercentValues {
			sio.currentSliderPercentValues[idx] = -1.0
			sio.stableCount[idx] = -1.0
			sio.oneLastSeen[idx] = -1.0
			sio.secondLastSeen[idx] = -1.0
		}
	}

	// for each slider:
	moveEvents := []SliderMoveEvent{}
	for sliderIdx, stringValue := range splitLine {

		// convert string values to integers ("1023" -> 1023)
		number, _ := strconv.Atoi(stringValue)

		// turns out the first line could come out dirty sometimes (i.e. "4558|925|41|643|220")
		// so let's check the first number for correctness just in case
		if sliderIdx == 0 && number > 1023 {
			logger.Debugw("Got malformed line from serial, ignoring", "line", line)
			return false
		}

		// map the value from raw to a "dirty" float between 0 and 1 (e.g. 0.15451...)
		dirtyFloat := float32(number) / 1023.0

		// normalize it to an actual volume scalar between 0.0 and 1.0 with 2 points of precision
		normalizedScalar := util.NormalizeScalar(dirtyFloat)

		// if sliders are inverted, take the complement of 1.0
		if sio.deej.config.InvertSliders {
			normalizedScalar = 1 - normalizedScalar
		}

		// check if it changes the desired state (could just be a jumpy raw slider value)
		if !util.IsNoiseFilter(&sio.stableCount, &sio.oneLastSeen, &sio.secondLastSeen, sliderIdx, normalizedScalar, sio.deej.config.NoiseReductionLevel) {
			if !util.SignificantlyDifferent(sio.currentSliderPercentValues[sliderIdx], normalizedScalar, sio.deej.config.NoiseReductionLevel) {
				continue
			}
			// if it does, update the saved value and create a move event
			sio.currentSliderPercentValues[sliderIdx] = normalizedScalar

			moveEvents = append(moveEvents, SliderMoveEvent{
				SliderID:     sliderIdx,
				PercentValue: normalizedScalar,
			})

			if sio.deej.Verbose() {
				logger.Debugw("Slider moved", "event", moveEvents[len(moveEvents)-1])
			}
		}
	}

	// deliver move events if there are any, towards all potential consumers
	if len(moveEvents) > 0 {
		for _, consumer := range sio.sliderMoveConsumers {
			for _, moveEvent := range moveEvents {
				consumer <- moveEvent
			}
		}
	}

	return true
}
