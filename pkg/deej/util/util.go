package util

import (
	"fmt"
	"math"
	"os"
	"os/exec"
	"os/signal"
	"regexp"
	"runtime"
	"syscall"
	"time"

	"github.com/jacobsa/go-serial/serial"
	"go.uber.org/zap"
)

// ExpectedLinePattern matches deej Arduino slider lines with at least two values.
var ExpectedLinePattern = regexp.MustCompile(`^\d{1,4}(\|\d{1,4})+\r?\n?$`)

// EnsureDirExists creates the given directory path if it doesn't already exist
func EnsureDirExists(path string) error {
	if err := os.MkdirAll(path, os.ModePerm); err != nil {
		return fmt.Errorf("ensure directory exists (%s): %w", path, err)
	}

	return nil
}

// FileExists checks if a file exists and is not a directory before we
// try using it to prevent further errors.
func FileExists(filename string) bool {
	info, err := os.Stat(filename)
	if os.IsNotExist(err) {
		return false
	}
	return !info.IsDir()
}

// Linux returns true if we're running on Linux
func Linux() bool {
	return runtime.GOOS == "linux"
}

// SetupCloseHandler creates a 'listener' on a new goroutine which will notify the
// program if it receives an interrupt from the OS
func SetupCloseHandler() chan os.Signal {
	c := make(chan os.Signal)
	signal.Notify(c, os.Interrupt, syscall.SIGTERM)

	return c
}

// GetCurrentWindowProcessNames returns the process names (including extension, if applicable)
// of the current foreground window. This includes child processes belonging to the window.
// This is currently only implemented for Windows
func GetCurrentWindowProcessNames() ([]string, error) {
	return getCurrentWindowProcessNames()
}

// OpenExternal spawns a detached window with the provided command and argument
func OpenExternal(logger *zap.SugaredLogger, cmd string, arg string) error {

	// use cmd for windows, bash for linux
	execCommandArgs := []string{"cmd.exe", "/C", "start", "/b", cmd, arg}
	if Linux() {
		execCommandArgs = []string{"/bin/bash", "-c", fmt.Sprintf("%s %s", cmd, arg)}
	}

	command := exec.Command(execCommandArgs[0], execCommandArgs[1:]...)

	if err := command.Run(); err != nil {
		logger.Warnw("Failed to spawn detached process",
			"command", cmd,
			"argument", arg,
			"error", err)

		return fmt.Errorf("spawn detached proc: %w", err)
	}

	return nil
}

// NormalizeScalar "trims" the given float32 to 2 points of precision (e.g. 0.15442 -> 0.15)
// This is used both for windows core audio volume levels and for cleaning up slider level values from serial
func NormalizeScalar(v float32) float32 {
	return float32(math.Floor(float64(v)*100) / 100.0)
}

// SignificantlyDifferent returns true if there's a significant enough volume difference between two given values
func SignificantlyDifferent(old float32, new float32, noiseReductionLevel string) bool {

	const (
		noiseReductionHigh    = "high"
		noiseReductionLow     = "low"
		noiseReductionPrecise = "precise"
	)

	// this threshold is solely responsible for dealing with hardware interference when
	// sliders are producing noisy values. this value should be a median value between two
	// round percent values. for instance, 0.025 means volume can move at 3% increments
	var significantDifferenceThreshold float64

	// choose our noise reduction level based on the config-provided value
	switch noiseReductionLevel {
	case noiseReductionHigh:
		significantDifferenceThreshold = 0.035
		break
	case noiseReductionLow:
		significantDifferenceThreshold = 0.015
		break
	case noiseReductionPrecise:
		significantDifferenceThreshold = 0.005
		break
	default:
		significantDifferenceThreshold = 0.025
		break
	}

	if math.Abs(float64(old-new)) >= significantDifferenceThreshold {
		return true
	}

	// special behavior is needed around the edges of 0.0 and 1.0 - this makes it snap (just a tiny bit) to them
	if (almostEquals(new, 1.0) && old != 1.0) || (almostEquals(new, 0.0) && old != 0.0) {
		return true
	}

	// values are close enough to not warrant any action
	return false
}

// a helper to make sure volume snaps correctly to 0 and 100, where appropriate
func almostEquals(a float32, b float32) bool {
	return math.Abs(float64(a-b)) < 0.000001
}

// IsNoiseFilter is a filter that determines if a new value is noise
// we check for the last 2 values for the given slider
func IsNoiseFilter(stableCount *[]float32, oneLastSeen *[]float32, secondLastSeen *[]float32, sliderIdx int, new float32, noiseReductionLevel string) bool {
	isNoise := false
	if new != (*secondLastSeen)[sliderIdx] {
		isNoise = false
		(*stableCount)[sliderIdx] = 0
		if new != (*oneLastSeen)[sliderIdx] {
			(*secondLastSeen)[sliderIdx] = (*oneLastSeen)[sliderIdx]
			(*oneLastSeen)[sliderIdx] = new
		} else {
			// nothing, we want to keep the second last value, because the hardware is most likely to be noisy from the direction the last it came
			// and this prevents a noise with a longer wave like: 2,2,2,2, 3,3,3,3, 2,2,2,2, 3,3,3,3
		}
	} else {
		if (*stableCount)[sliderIdx] <= 10 {
			// if the noise have a wave length greater than 10, it will't be considered noise
			// but if we increase this number, we will get more delay to change for example to 3 from 2 if previous value was 3
			isNoise = true
			(*stableCount)[sliderIdx] += 1
		} else {
			isNoise = false
			(*secondLastSeen)[sliderIdx] = (*oneLastSeen)[sliderIdx]
			(*oneLastSeen)[sliderIdx] = new
			(*stableCount)[sliderIdx] = 0
		}
	}
	return isNoise
}

// ListAvailableCOMPorts returns a list of available COM ports on Windows
func ListAvailableCOMPorts(logger *zap.SugaredLogger) ([]string, error) {
	ports := []string{}
	logger.Infow("Listing available COM ports")
	// Try COM1 through COM50 (reasonable range for most systems)
	for i := 1; i <= 50; i++ {
		portName := fmt.Sprintf("COM%d", i)
		logger.Infow("Checking port", "port", portName)
		// Try to open the port briefly to see if it exists
		options := serial.OpenOptions{
			PortName:        portName,
			BaudRate:        9600,
			DataBits:        8,
			StopBits:        1,
			MinimumReadSize: 0,
		}

		conn, err := serial.Open(options)
		if err == nil {
			logger.Infow("Port is available", "port", portName)
			conn.Close()
			ports = append(ports, portName)
		} else {
			logger.Infow("Port is not available", "port", portName, "error", err)
		}
	}

	return ports, nil
}

// IsDeejArduino checks if a COM port contains a deej Arduino by attempting to read
// the expected data format (e.g., "1023|512|0|256|1023\r\n")
func IsDeejArduino(portName string, baudRate int, logger *zap.SugaredLogger) bool {
	logger.Infow("Checking if port is a deej Arduino", "port", portName)
	options := serial.OpenOptions{
		PortName:        portName,
		BaudRate:        uint(baudRate),
		DataBits:        8,
		StopBits:        1,
		MinimumReadSize: 0,
	}
	conn, err := serial.Open(options)
	if err != nil {
		logger.Infow("Port is not a available for checking it", "port", portName, "error", err)
		return false
	}
	defer func() {
		logger.Infow("closing conn with defer", "port", portName)
		conn.Close()
	}()

	// Read a few lines to see if we get the expected format
	expectedPattern := regexp.MustCompile(`^\d{1,4}(\|\d{1,4})+`)

	for i := 0; i < 3; i++ { // Try up to 3 lines
		buffer := make([]byte, 100)
		logger.Infow("Reading from port", "port", portName)

		// Crear un channel para el resultado de la lectura
		readResult := make(chan struct {
			n   int
			err error
		})

		// Ejecutar la lectura en una goroutine
		go func() {
			n, err := conn.Read(buffer)
			readResult <- struct {
				n   int
				err error
			}{n, err}
		}()

		// Esperar con timeout (2 segundos)
		select {
		case result := <-readResult:
			logger.Infow("Read from port", "port", portName, "n", result.n)
			if result.err != nil || result.n == 0 {
				logger.Infow("Error reading from port", "port", portName, "error", result.err)
				continue
			}

			line := string(buffer[:result.n])
			logger.Infow("Line read from port", "port", portName, "line", line)
			if expectedPattern.MatchString(line) {
				logger.Infow("Found deej Arduino on port", "port", portName)
				return true
			}
		case <-time.After(500 * time.Millisecond):
			logger.Infow("Timeout reading from port", "port", portName)
			continue
		}
	}

	return false
}

// FindDeejArduinoPortWithStop searches for a deej Arduino across available COM ports
// It will continuously search until the Arduino is found or the stop channel receives a signal
func FindDeejArduinoPortWithStop(stopChan <-chan bool, baudRate int, loopDelay time.Duration, logger *zap.SugaredLogger) (string, error) {
	// Channel para recibir el resultado
	resultChan := make(chan struct {
		port string
		err  error
	})

	// Goroutine que ejecuta el bucle de búsqueda
	go func() {
		for {
			// Verificar si se debe detener
			select {
			case <-stopChan:
				resultChan <- struct {
					port string
					err  error
				}{"", fmt.Errorf("búsqueda cancelada por señal de stop")}
				return
			default:
				// Continuar con la búsqueda
			}

			logger.Infow("Buscando puertos COM disponibles...")
			ports, err := ListAvailableCOMPorts(logger)
			if err != nil {
				logger.Warnw("Error al listar puertos COM", "error", err)
				select {
				case <-time.After(loopDelay):
					continue
				case <-stopChan:
					resultChan <- struct {
						port string
						err  error
					}{"", fmt.Errorf("búsqueda cancelada por señal de stop")}
					return
				}
			}

			logger.Infow("Verificando puertos en busca del Arduino deej", "puertos", len(ports))
			for _, port := range ports {
				// Verificar stop antes de cada puerto
				select {
				case <-stopChan:
					resultChan <- struct {
						port string
						err  error
					}{"", fmt.Errorf("búsqueda cancelada por señal de stop")}
					return
				default:
				}

				logger.Infow("Verificando puerto", "puerto", port)
				if IsDeejArduino(port, baudRate, logger) {
					logger.Infow("¡Arduino deej encontrado en puerto!", "puerto", port)
					resultChan <- struct {
						port string
						err  error
					}{port, nil}
					return
				}
			}

			logger.Infow("Arduino no encontrado en esta iteración, esperando antes del siguiente intento", "delay", loopDelay)
			select {
			case <-time.After(loopDelay):
				continue
			case <-stopChan:
				resultChan <- struct {
					port string
					err  error
				}{"", fmt.Errorf("búsqueda cancelada por señal de stop")}
				return
			}
		}
	}()

	// Esperar el resultado
	result := <-resultChan
	return result.port, result.err
}
