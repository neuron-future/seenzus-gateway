package panther

import (
	"context"
	"crypto/rand"
	"fmt"
	"time"

	"github.com/godbus/dbus/v5"
)

const (
	nm                  = "org.freedesktop.NetworkManager"
	manager        path = "/org/freedesktop/NetworkManager"
	wirelessDevice      = nm + ".Device.Wireless"
	wifiSetting         = "802-11-wireless"
)

type networkManager struct{ object func(path) dbus.BusObject }

// Pin a unique owner so a restart cannot recycle a path between activation and cleanup.
func managerClient(ctx context.Context, bus *dbus.Conn) (networkManager, error) {
	var owner string
	if err := bus.BusObject().CallWithContext(ctx, "org.freedesktop.DBus.GetNameOwner", 0, nm).Store(&owner); err != nil || owner == "" {
		return networkManager{}, errDenied
	}
	return networkManager{func(p path) dbus.BusObject { return bus.Object(owner, p) }}, nil
}

func (n networkManager) property(ctx context.Context, p path, iface, name string) any {
	var v dbus.Variant
	if n.object(p).CallWithContext(ctx, properties+".Get", 0, iface, name).Store(&v) != nil {
		return nil
	}
	return v.Value()
}

func (n networkManager) radio(ctx context.Context) (path, error) {
	var devices []path
	if n.object(manager).CallWithContext(ctx, nm+".GetDevices", 0).Store(&devices) == nil {
		for _, d := range devices {
			if n.property(ctx, d, nm+".Device", "DeviceType") == uint32(2) && n.property(ctx, d, nm+".Device", "Managed") == true {
				return d, nil
			}
		}
	}
	return "", errDenied
}

func (n networkManager) networks(ctx context.Context) ([]string, error) {
	d, err := n.radio(ctx)
	if err != nil {
		return nil, err
	}
	dev := n.object(d)
	last := n.property(ctx, d, wirelessDevice, "LastScan")
	if dev.CallWithContext(ctx, wirelessDevice+".RequestScan", 0, values{}).Err == nil {
		for range 10 {
			select {
			case <-ctx.Done():
				return nil, errDenied
			case <-time.After(500 * time.Millisecond):
			}
			if n.property(ctx, d, wirelessDevice, "LastScan") != last {
				break
			}
		}
	}
	var aps []path
	if dev.CallWithContext(ctx, wirelessDevice+".GetAllAccessPoints", 0).Store(&aps) != nil {
		return nil, errDenied
	}
	var names []string
	seen := map[string]bool{}
	for _, ap := range aps {
		raw, _ := n.property(ctx, ap, nm+".AccessPoint", "Ssid").([]byte)
		if name := string(raw); validName(name) && !seen[name] {
			names = append(names, name)
			seen[name] = true
		}
		if ctx.Err() != nil || len(names) == 24 {
			break
		}
	}
	return names, nil
}

func profile(c credentials) map[string]values {
	var b [16]byte
	rand.Read(b[:])
	b[6] = b[6]&15 | 64
	b[8] = b[8]&63 | 128
	uuid := fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
	return map[string]values{
		"connection":              {"type": variant(wifiSetting), "id": variant("seenzus-gateway Wi-Fi"), "uuid": variant(uuid), "autoconnect": variant(false)},
		wifiSetting:               {"ssid": variant([]byte(c.SSID)), "mode": variant("infrastructure")},
		wifiSetting + "-security": {"key-mgmt": variant("wpa-psk"), "psk": variant(c.Password)},
		"ipv4":                    {"method": variant("auto")},
		"ipv6":                    {"method": variant("auto")},
	}
}

// Cancellation of a D-Bus call does not cancel processing in NetworkManager.
// The add may still be waiting for authorization when our first lookup runs.
// Only this attempt's UUID, on the same bus owner, may be removed.
func (n networkManager) discard(uuid string, known path) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	for ctx.Err() == nil {
		var p path
		err := n.object(manager+"/Settings").CallWithContext(ctx, nm+".Settings.GetConnectionByUuid", 0, uuid).Store(&p)
		if err == nil && p.IsValid() && p != "/" {
			if known != "" && known != p {
				return
			}
			if n.object(p).CallWithContext(ctx, nm+".Settings.Connection.Delete", 0).Err == nil {
				return
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// A late AddConnectionUnsaved can outlive even the cleanup deadline. It
// must not contain the household SSID or PSK, or request radio activation.
// NetworkManager requires a nonempty SSID even on an inactive profile.
func reservation(uuid string) map[string]values {
	return map[string]values{
		"connection":              {"type": variant(wifiSetting), "id": variant("seenzus-gateway setup"), "uuid": variant(uuid), "autoconnect": variant(false)},
		wifiSetting:               {"ssid": variant([]byte("seenzus-gateway-" + uuid[:12])), "mode": variant("infrastructure")},
		wifiSetting + "-security": {"key-mgmt": variant("wpa-psk"), "psk-flags": variant(uint32(2))},
	}
}
func (n networkManager) connect(parent context.Context, c credentials) error {
	ctx, cancel := context.WithTimeout(parent, 40*time.Second)
	defer cancel()
	d, err := n.radio(ctx)
	if err != nil || ctx.Err() != nil {
		return errDenied
	}
	trial := profile(c)
	uuid := trial["connection"]["uuid"].Value().(string)
	var settings, active path
	if n.object(manager+"/Settings").CallWithContext(ctx, nm+".Settings.AddConnectionUnsaved", 0, reservation(uuid)).Store(&settings) != nil || !settings.IsValid() || settings == "/" {
		n.discard(uuid, "")
		return errDenied
	}
	// Only a known, removable profile may receive credentials or activate.
	// Keep each D-Bus call separate so cancellation prevents the next step.
	committed := false
	defer func() {
		if !committed {
			n.discard(uuid, settings)
		}
	}()
	connection := n.object(settings)
	if ctx.Err() != nil || connection.CallWithContext(ctx, nm+".Settings.Connection.UpdateUnsaved", 0, trial).Err != nil {
		return errDenied
	}
	if ctx.Err() != nil || n.object(manager).CallWithContext(ctx, nm+".ActivateConnection", 0, settings, d, path("/")).Store(&active) != nil || !active.IsValid() || active == "/" {
		return errDenied
	}
	for ctx.Err() == nil {
		state := n.property(ctx, active, nm+".Connection.Active", "State")
		if state == uint32(2) {
			if ctx.Err() != nil {
				break
			}
			// Update persists the full profile and enables autoconnect in one call.
			trial["connection"]["autoconnect"] = variant(true)
			if connection.CallWithContext(ctx, nm+".Settings.Connection.Update", 0, trial).Err == nil {
				committed = true
				return nil
			}
			break
		}
		if state == nil || state == uint32(3) || state == uint32(4) {
			break
		}
		select {
		case <-ctx.Done():
		case <-time.After(400 * time.Millisecond):
		}
	}

	return errDenied
}
