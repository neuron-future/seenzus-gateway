package panther

import (
	"context"
	"strings"
	"time"

	"github.com/godbus/dbus/v5"
)

const (
	bluez                          = "org.bluez"
	adapter        dbus.ObjectPath = "/org/bluez/hci0"
	app            dbus.ObjectPath = "/ai/seenzus/gateway/setup"
	service        dbus.ObjectPath = app + "/service0"
	advertisement  dbus.ObjectPath = "/ai/seenzus/gateway/advertisement"
	characteristic                 = "org.bluez.GattCharacteristic1"
	properties                     = "org.freedesktop.DBus.Properties"
)

type values = map[string]dbus.Variant
type objects = map[dbus.ObjectPath]map[string]values
type path = dbus.ObjectPath

var variant = dbus.MakeVariant

func attributes() objects {
	tree := objects{service: {"org.bluez.GattService1": {"UUID": variant(serviceUUID), "Primary": variant(true)}}}
	for i, id := range []string{challenge, config, status, scan} {
		flags := []string{"read", "write"}
		if id == status {
			flags = []string{"read"}
		}
		if id == config {
			flags = []string{"write"}
		}
		tree[service+"/char"+path('0'+rune(i))] = map[string]values{characteristic: {"Service": variant(service), "UUID": variant(id), "Flags": variant(flags)}}
	}
	return tree
}

var denied = dbus.NewError("org.bluez.Error.NotPermitted", nil)

// BlueZ supplies the device path. Accept it only from the unique name of the
// daemon to which we registered, never a local process pretending to be BlueZ.
type attribute struct {
	window *window
	owner  dbus.Sender
	id     string
}

func (a attribute) caller(sender dbus.Sender, v values) (string, uint16) {
	d, _ := v["device"].Value().(path)
	if a.owner == "" || sender != a.owner || !d.IsValid() || !strings.HasPrefix(string(d), string(adapter)+"/dev_") {
		return "", 0
	}
	var offset uint16
	if val, ok := v["offset"]; ok {
		var valid bool
		offset, valid = val.Value().(uint16)
		if !valid {
			return "", 0
		}
	}
	return string(d), offset
}

func (a attribute) ReadValue(sender dbus.Sender, v values) ([]byte, *dbus.Error) {
	d, offset := a.caller(sender, v)
	data, err := a.window.read(d, a.id, offset)
	if err != nil {
		return nil, denied
	}
	return data, nil
}
func (a attribute) WriteValue(sender dbus.Sender, b []byte, v values) *dbus.Error {
	d, offset := a.caller(sender, v)
	if offset != 0 || a.window.write(d, a.id, b) != nil {
		return denied
	}
	return nil
}

func register(ctx context.Context, bus *dbus.Conn, w *window, release context.CancelFunc) error {
	var owner string
	if err := bus.BusObject().CallWithContext(ctx, "org.freedesktop.DBus.GetNameOwner", 0, bluez).Store(&owner); err != nil || owner == "" {
		return errDenied
	}
	tree := attributes()
	for p, interfaces := range tree {
		if props, ok := interfaces[characteristic]; ok {
			a := attribute{w, dbus.Sender(owner), props["UUID"].Value().(string)}
			if e := bus.Export(a, p, characteristic); e != nil {
				return e
			}
		}
	}
	if e := bus.ExportMethodTable(map[string]any{"GetManagedObjects": func() (objects, *dbus.Error) { return tree, nil }}, app, "org.freedesktop.DBus.ObjectManager"); e != nil {
		return e
	}
	if e := bus.ExportMethodTable(map[string]any{"GetAll": func(iface string) (values, *dbus.Error) {
		if iface != "org.bluez.LEAdvertisement1" {
			return nil, denied
		}
		return values{"Type": variant("peripheral"), "ServiceUUIDs": variant([]string{serviceUUID}), "LocalName": variant("seenzus-gateway")}, nil
	}}, advertisement, properties); e != nil {
		return e
	}
	if e := bus.ExportMethodTable(map[string]any{"Release": func(sender dbus.Sender) *dbus.Error {
		if string(sender) != owner {
			return denied
		}
		release()
		return nil
	}}, advertisement, "org.bluez.LEAdvertisement1"); e != nil {
		return e
	}
	dev := bus.Object(owner, adapter)
	if e := dev.CallWithContext(ctx, "org.bluez.GattManager1.RegisterApplication", 0, app, values{}).Err; e != nil {
		return e
	}
	return dev.CallWithContext(ctx, "org.bluez.LEAdvertisingManager1.RegisterAdvertisement", 0, advertisement, values{}).Err
}

// A dedicated bus connection owns both registrations. Disconnect removes the
// advertisement and all attributes, including partial registration on errors.
func advertise(parent context.Context, l label, deadline time.Time, active func() bool, provision Provision) error {
	ctx, cancel := context.WithDeadline(parent, deadline)
	defer cancel()
	bus, e := dbus.ConnectSystemBus(dbus.WithContext(ctx))
	if e != nil {
		return e
	}
	defer bus.Close()
	// Keep a separate NetworkManager connection alive until in-flight cleanup
	// finishes. Closing the GATT bus must immediately revoke the advertisement.
	network, err := dbus.ConnectSystemBus()
	if err != nil {
		return err
	}
	defer network.Close()
	wifi, err := managerClient(ctx, network)
	if err != nil {
		return err
	}
	w := &window{ctx: ctx, label: l, provision: provision, wifi: wifi, peers: make(map[string]*peer)}
	defer func() { cancel(); w.drain() }()
	reg, stop := context.WithTimeout(ctx, 12*time.Second)
	defer stop()
	if !active() {
		return errDenied
	}
	if err := register(reg, bus, w, cancel); err != nil {
		return err
	}
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-bus.Context().Done():
			return errDenied
		case <-tick.C:
			if !active() {
				return nil
			}
		}
	}
}
