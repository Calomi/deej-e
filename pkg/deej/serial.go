package deej

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/jacobsa/go-serial/serial"
	"go.uber.org/zap"

	"github.com/omriharel/deej/pkg/deej/util"
)

// SerialIO provides a deej-aware abstraction layer to managing serial I/O
type SerialIO struct {
	deej   *Deej
	logger *zap.SugaredLogger

	stopChannel chan bool
	connected   bool
	searching   bool
	connOptions serial.OpenOptions
	conn        io.ReadWriteCloser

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
		stopChannel:         make(chan bool, 1),
		connected:           false,
		conn:                nil,
		sliderMoveConsumers: []chan SliderMoveEvent{},
	}

	logger.Debug("Created serial i/o instance")

	// respond to config changes
	sio.setupOnConfigReload()

	return sio, nil
}

// Start attempts to connect to our arduino chip
func (sio *SerialIO) Start() error {

	// don't allow multiple concurrent connections
	if sio.connected {
		sio.logger.Warn("Already connected, can't start another without closing first")
		return errors.New("serial: connection already active")
	}

	// First try the configured port
	configuredPort := sio.deej.config.ConnectionInfo.COMPort
	configuredPortErr := sio.connectToPort(configuredPort)
	if configuredPortErr == nil {
		return nil
	}

	// If auto-detect is disabled, return the error
	if !sio.deej.config.AutoDetectArduino {
		sio.logger.Warnw("Auto-detect is disabled, not searching for Arduino", "configuredPort", configuredPort)
		return fmt.Errorf("failed to connect to configured port %s and auto-detect is disabled: %w", configuredPort, configuredPortErr)
	}

	// If configured port fails, try to find Arduino automatically
	sio.logger.Infow("Configured port failed, searching for deej Arduino automatically",
		"configuredPort", configuredPort,
		"error", configuredPortErr)

	sio.deej.notifier.Notify("Buscando Arduino deej", "Conecta el cable USB para continuar.")

	for {
		sio.searching = true
		foundPort, err := util.FindDeejArduinoPortWithStop(sio.stopChannel, sio.deej.config.ConnectionInfo.BaudRate, 2*time.Second, sio.logger)
		sio.searching = false
		if err != nil {
			sio.logger.Warnw("Failed to find deej Arduino automatically", "error", err)
			return fmt.Errorf("find deej Arduino: %w", err)
		}

		sio.logger.Infow("Found deej Arduino on port", "foundPort", foundPort)

		// Try to connect to the found port
		if err := sio.connectToPort(foundPort); err != nil {
			sio.logger.Warnw("Failed to connect to found port, continuing search", "port", foundPort, "error", err)
			continue
		}

		// Update the config with the found port for future use
		sio.deej.config.ConnectionInfo.COMPort = foundPort
		sio.logger.Infow("Updated config with found port", "newPort", foundPort)
		sio.deej.notifier.Notify("Arduino conectado", fmt.Sprintf("Conectado en %s.", foundPort))

		return nil
	}
}

// connectToPort attempts to connect to a specific port
func (sio *SerialIO) connectToPort(portName string) error {
	// set minimum read size according to platform (0 for windows, 1 for linux)
	// this prevents a rare bug on windows where serial reads get congested,
	// resulting in significant lag
	minimumReadSize := 0
	if util.Linux() {
		minimumReadSize = 1
	}

	sio.connOptions = serial.OpenOptions{
		PortName:        portName,
		BaudRate:        uint(sio.deej.config.ConnectionInfo.BaudRate),
		DataBits:        8,
		StopBits:        1,
		MinimumReadSize: uint(minimumReadSize),
	}

	sio.logger.Debugw("Attempting serial connection",
		"comPort", sio.connOptions.PortName,
		"baudRate", sio.connOptions.BaudRate,
		"minReadSize", minimumReadSize)

	var err error
	sio.conn, err = serial.Open(sio.connOptions)
	if err != nil {
		sio.logger.Warnw("Failed to open serial connection", "error", err)
		return fmt.Errorf("open serial connection: %w", err)
	}

	namedLogger := sio.logger.Named(strings.ToLower(sio.connOptions.PortName))
	connReader := bufio.NewReader(sio.conn)

	if sio.deej.config.AutoDetectArduino {
		if err := sio.waitForExpectedLine(namedLogger, sio.conn, connReader, 2*time.Second); err != nil {
			sio.conn = nil
			return fmt.Errorf("validate serial connection: %w", err)
		}
	}

	namedLogger.Infow("Connected", "conn", sio.conn)
	sio.connected = true

	// read lines or await a stop
	go func() {
		lineChannel := sio.readLine(namedLogger, connReader)

		for {
			select {
			case <-sio.stopChannel:
				sio.close(namedLogger)
				return
			case line := <-lineChannel:
				sio.handleLine(namedLogger, line)
			}
		}
	}()

	return nil
}

// Stop signals us to shut down our serial connection, if one is active
func (sio *SerialIO) Stop() {
	if sio.connected || sio.searching {
		sio.logger.Debug("Shutting down serial connection")
		select {
		case sio.stopChannel <- true:
		default:
			sio.logger.Debug("Serial stop already pending")
		}
	} else {
		sio.logger.Debug("Not currently connected, nothing to stop")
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

	const stopDelay = 50 * time.Millisecond

	go func() {
		for {
			select {
			case <-configReloadedChannel:

				// make any config reload unset our slider number to ensure process volumes are being re-set
				// (the next read line will emit SliderMoveEvent instances for all sliders)\
				// this needs to happen after a small delay, because the session map will also re-acquire sessions
				// whenever the config file is reloaded, and we don't want it to receive these move events while the map
				// is still cleared. this is kind of ugly, but shouldn't cause any issues
				go func() {
					<-time.After(stopDelay)
					sio.lastKnownNumSliders = 0
				}()

				// if connection params have changed, attempt to stop and start the connection
				if sio.deej.config.ConnectionInfo.COMPort != sio.connOptions.PortName ||
					uint(sio.deej.config.ConnectionInfo.BaudRate) != sio.connOptions.BaudRate {

					sio.logger.Info("Detected change in connection parameters, attempting to renew connection")
					sio.Stop()

					// let the connection close
					<-time.After(stopDelay)

					if err := sio.Start(); err != nil {
						sio.logger.Warnw("Failed to renew connection after parameter change", "error", err)
					} else {
						sio.logger.Debug("Renewed connection successfully")
					}
				}
			}
		}
	}()
}

func (sio *SerialIO) refreshArduino() {
	const stopDelay = 50 * time.Millisecond
	sio.logger.Info("Refreshing Arduino, attempting to renew connection")
	sio.Stop()

	<-time.After(stopDelay)

	if err := sio.Start(); err != nil {
		sio.logger.Warnw("Failed to renew connection after parameter change", "error", err)
	} else {
		sio.logger.Debug("Renewed connection successfully")
	}
}

func (sio *SerialIO) close(logger *zap.SugaredLogger) {
	if err := sio.conn.Close(); err != nil {
		logger.Warnw("Failed to close serial connection", "error", err)
	} else {
		logger.Debug("Serial connection closed")
	}

	sio.conn = nil
	sio.connected = false
}

func (sio *SerialIO) waitForExpectedLine(logger *zap.SugaredLogger, conn io.Closer, reader *bufio.Reader, timeout time.Duration) error {
	timer := time.NewTimer(timeout)
	defer timer.Stop()

	closeConn := func() {
		if err := conn.Close(); err != nil {
			logger.Debugw("Failed to close serial connection after validation failure", "error", err)
		}
	}

	for {
		readResult := make(chan serialLineReadResult, 1)
		go func() {
			line, err := reader.ReadString('\n')
			readResult <- serialLineReadResult{line: line, err: err}
		}()

		select {
		case result := <-readResult:
			if result.err != nil {
				closeConn()
				return fmt.Errorf("read validation line: %w", result.err)
			}

			if sio.deej.Verbose() {
				logger.Debugw("Read validation line", "line", result.line)
			}

			if util.ExpectedLinePattern.MatchString(result.line) {
				return nil
			}

			logger.Debugw("Ignoring non-deej serial line during validation", "line", result.line)
		case <-timer.C:
			closeConn()
			return fmt.Errorf("timed out waiting for deej serial data")
		}
	}
}

func (sio *SerialIO) readLine(logger *zap.SugaredLogger, reader *bufio.Reader) chan string {
	ch := make(chan string)

	go func() {
		for {
			line, err := reader.ReadString('\n')
			if err != nil {

				if sio.deej.Verbose() {
					logger.Warnw("Failed to read line from serial", "error", err, "line", line)
				}

				// Si hay un error de lectura, intentamos reconectar
				sio.handleDisconnect(logger)
				// si logramos reconectar, retornamos aquí de todas formas, pues el sio.Start levantará un thread nuevo con este loop
				return
			}

			if sio.deej.Verbose() {
				logger.Debugw("Read new line", "line", line)
			}

			// deliver the line to the channel
			ch <- line
		}
	}()

	return ch
}

func (sio *SerialIO) handleDisconnect(logger *zap.SugaredLogger) {
	// TODO esto podría ser una config
	const maxRetries = 0               // 0 significa intentos infinitos
	const retryDelay = 2 * time.Second // Delay entre intentos
	retries := 0

	for maxRetries == 0 || retries < maxRetries {
		logger.Infow("Intentando reconectar al Arduino...", "intento", retries+1)
		sio.refreshArduino()

		if sio.connected {
			logger.Info("Reconexión exitosa al Arduino")
			return
		}
		if sio.deej.Verbose() {
			logger.Warnw("Fallo al reconectar", "intento", retries+1)
		}
		retries++
		time.Sleep(retryDelay) // Esperamos antes del siguiente intento
	}

	logger.Error("No se pudo reconectar al Arduino después de múltiples intentos")
}

func (sio *SerialIO) handleLine(logger *zap.SugaredLogger, line string) {

	// this function receives an unsanitized line which is guaranteed to end with LF,
	// but most lines will end with CRLF. it may also have garbage instead of
	// deej-formatted values, so we must check for that! just ignore bad ones
	if !util.ExpectedLinePattern.MatchString(line) {
		return
	}

	// trim the suffix
	line = strings.TrimSuffix(line, "\r\n")

	// split on pipe (|), this gives a slice of numerical strings between "0" and "1023"
	splitLine := strings.Split(line, "|")
	numSliders := len(splitLine)

	// update our slider count, if needed - this will send slider move events for all
	if numSliders != sio.lastKnownNumSliders {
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
			sio.logger.Debugw("Got malformed line from serial, ignoring", "line", line)
			return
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
}
