package main

import (
	"context"
	"net"
	"os"
	"strconv"
	"time"

	"github.com/godbus/dbus/v5"
)

const busTimeout = 2 * time.Second

// Signals are only invalidation hints. Coalesce them into one bounded slot;
// neither a stale signal nor a lost signal can synthesize a disconnect.
type eventQueue chan struct{}

func (q eventQueue) DeliverSignal(iface, name string, s *dbus.Signal) {
	relevant := false
	switch iface + "." + name {
	case busAPI + ".NameOwnerChanged":
		relevant = s.Sender == busAPI && len(s.Body) == 3 && s.Body[0] == bluez
	case objectManager + ".InterfacesAdded":
		if len(s.Body) == 2 {
			if props, ok := s.Body[1].(map[string]map[string]dbus.Variant); ok {
				_, d := props[device1]
				_, a := props[adapter1]
				relevant = d || a
			}
		}
	case objectManager + ".InterfacesRemoved":
		if len(s.Body) == 2 {
			if ifaces, ok := s.Body[1].([]string); ok {
				for _, i := range ifaces {
					if i == device1 || i == adapter1 {
						relevant = true
						break
					}
				}
			}
		}
	case propertiesIface + ".PropertiesChanged":
		if len(s.Body) == 3 && s.Body[0] == device1 {
			if props, ok := s.Body[1].(map[string]dbus.Variant); ok {
				_, c := props["Connected"]
				_, u := props["UUIDs"]
				relevant = c || u
			}
			if props, ok := s.Body[2].([]string); ok {
				for _, p := range props {
					if p == "Connected" || p == "UUIDs" {
						relevant = true
						break
					}
				}
			}
		}
	}
	if relevant {
		select {
		case q <- struct{}{}:
		default:
		}
	}
}

func (q eventQueue) pending() bool {
	select {
	case <-q:
		return true
	default:
		return false
	}
}

type blueZBus struct {
	conn        *dbus.Conn
	raw         net.Conn
	events      eventQueue
	cancelClose func() bool
}

func openBlueZ(parent context.Context, socket string) (*blueZBus, error) {
	ctx, cancel := context.WithTimeout(parent, busTimeout)
	defer cancel()
	deadline, _ := ctx.Deadline()
	raw, err := (&net.Dialer{}).DialContext(ctx, "unix", socket)
	if err != nil {
		return nil, err
	}
	w := &blueZBus{raw: raw, events: make(eventQueue, 1)}
	w.cancelClose = context.AfterFunc(parent, func() { _ = raw.Close() })
	if err := raw.SetDeadline(deadline); err != nil {
		w.close()
		return nil, err
	}
	conn, err := dbus.NewConn(raw, dbus.WithContext(parent), dbus.WithSignalHandler(w.events))
	if err != nil {
		w.close()
		return nil, err
	}
	w.conn = conn
	if err := conn.Auth([]dbus.Auth{dbus.AuthExternal(strconv.Itoa(os.Geteuid()))}); err != nil {
		w.close()
		return nil, err
	}
	if err := conn.Hello(); err != nil {
		w.close()
		return nil, err
	}
	for _, rule := range [][]dbus.MatchOption{
		{dbus.WithMatchSender(busAPI), dbus.WithMatchInterface(busAPI), dbus.WithMatchMember("NameOwnerChanged"), dbus.WithMatchArg(0, bluez)},
		{dbus.WithMatchSender(bluez), dbus.WithMatchInterface(objectManager), dbus.WithMatchMember("InterfacesAdded")},
		{dbus.WithMatchSender(bluez), dbus.WithMatchInterface(objectManager), dbus.WithMatchMember("InterfacesRemoved")},
		{dbus.WithMatchSender(bluez), dbus.WithMatchInterface(propertiesIface), dbus.WithMatchMember("PropertiesChanged"), dbus.WithMatchArg(0, device1)},
	} {
		if err := conn.AddMatchSignalContext(ctx, rule...); err != nil {
			w.close()
			return nil, err
		}
	}
	if err := raw.SetDeadline(time.Time{}); err != nil {
		w.close()
		return nil, err
	}
	return w, nil
}

func (w *blueZBus) close() {
	w.cancelClose()
	_ = w.raw.Close()
	if w.conn != nil {
		_ = w.conn.Close()
	}
}

func (w *blueZBus) snapshot(parent context.Context) int {
	w.events.pending()
	ctx, cancel := context.WithTimeout(parent, busTimeout)
	defer cancel()
	deadline, _ := ctx.Deadline()
	if w.raw.SetWriteDeadline(deadline) != nil {
		return -1
	}
	var owner, after string
	lookup := func(out *string) error {
		return w.conn.BusObject().CallWithContext(ctx, busAPI+".GetNameOwner", 0, bluez).Store(out)
	}
	if lookup(&owner) != nil || len(owner) < 2 || owner[0] != ':' {
		return -1
	}
	var state managedObjects
	if err := w.conn.Object(owner, "/").CallWithContext(ctx, objectManager+".GetManagedObjects", 0).Store(&state); err != nil {
		return -1
	}
	if lookup(&after) != nil || owner != after || w.conn.Context().Err() != nil || ctx.Err() != nil {
		return -1
	}
	count := sourceCount(state)
	if w.events.pending() {
		// Preserve the hint for a fresh query rather than acting on this sample.
		select {
		case w.events <- struct{}{}:
		default:
		}
		return -1
	}
	return count
}
