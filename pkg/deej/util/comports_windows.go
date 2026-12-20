package util

import (
	"errors"
	"sort"

	"go.uber.org/zap"
	"golang.org/x/sys/windows/registry"
)

func listAvailableCOMPorts(logger *zap.SugaredLogger) ([]string, error) {
	key, err := registry.OpenKey(registry.LOCAL_MACHINE, `HARDWARE\DEVICEMAP\SERIALCOMM`, registry.QUERY_VALUE)
	if err != nil {

		// windows only creates this key while at least one serial device is present
		if errors.Is(err, registry.ErrNotExist) {
			return []string{}, nil
		}

		return nil, err
	}
	defer key.Close()

	valueNames, err := key.ReadValueNames(-1)
	if err != nil {
		return nil, err
	}

	ports := []string{}
	for _, valueName := range valueNames {
		port, _, err := key.GetStringValue(valueName)
		if err != nil {
			logger.Debugw("Failed to read COM port from registry", "valueName", valueName, "error", err)
			continue
		}

		if port != "" {
			ports = append(ports, port)
		}
	}

	sort.Strings(ports)
	return ports, nil
}
