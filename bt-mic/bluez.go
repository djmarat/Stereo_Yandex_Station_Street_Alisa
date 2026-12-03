package main

import (
	"strings"

	"github.com/godbus/dbus/v5"
)

const (
	bluez           = "org.bluez"
	adapter1        = bluez + ".Adapter1"
	device1         = bluez + ".Device1"
	audioSource     = "0000110a-0000-1000-8000-00805f9b34fb"
	objectManager   = "org.freedesktop.DBus.ObjectManager"
	propertiesIface = "org.freedesktop.DBus.Properties"
	busAPI          = "org.freedesktop.DBus"
)

type managedObjects map[dbus.ObjectPath]map[string]map[string]dbus.Variant

func sourceCount(objects managedObjects) int {
	adapterSeen := false
	count := 0
	for _, ifaces := range objects {
		if _, ok := ifaces[adapter1]; ok {
			adapterSeen = true
		}
		p, ok := ifaces[device1]
		if !ok {
			continue
		}
		connected, connectedKnown := p["Connected"].Value().(bool)
		uuids, uuidsKnown := p["UUIDs"].Value().([]string)
		if !connectedKnown || !uuidsKnown || (connected && len(uuids) == 0) {
			return -1
		}
		if !connected {
			continue
		}
		for _, uuid := range uuids {
			if strings.EqualFold(uuid, audioSource) {
				count++
				break
			}
		}
	}
	if !adapterSeen {
		return -1
	}
	return count
}
