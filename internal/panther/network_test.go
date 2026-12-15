package panther

import (
	"context"
	"regexp"
	"testing"
	"testing/synctest"

	"github.com/godbus/dbus/v5"
)

type fakeObject struct {
	dbus.BusObject
	handle func(context.Context, string, []any) *dbus.Call
}

func (o fakeObject) CallWithContext(ctx context.Context, method string, _ dbus.Flags, args ...any) *dbus.Call {
	return o.handle(ctx, method, args)
}

func TestNetworkManagerActivation(t *testing.T) {
	ids := map[string]bool{}
	for _, scenario := range []string{"success", "deactivated", "lost-add-reply", "late-add", "cancel-after-add", "cancel-after-secrets", "lost-activation-reply", "cancel-before-update", "lost-update-reply", "changed-path"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				var uuid string
				var saved, removed, activated, configured bool
				var lateAdd func()
				lookups := 0
				call := func(v ...any) *dbus.Call { return &dbus.Call{Body: v} }
				n := networkManager{func(p path) dbus.BusObject {
					return fakeObject{handle: func(callCtx context.Context, method string, args []any) *dbus.Call {
						switch method {
						case nm + ".GetDevices":
							return call([]path{"/radio"})
						case properties + ".Get":
							switch args[1] {
							case "Managed":
								return call(variant(true))
							case "DeviceType":
								return call(variant(uint32(2)))
							case "State":
								if !activated {
									t.Fatal("status before activation")
								}
								if scenario == "cancel-before-update" {
									cancel()
								}
								if scenario == "deactivated" || scenario == "changed-path" {
									return call(variant(uint32(4)))
								}
								return call(variant(uint32(2)))
							}
						case nm + ".Settings.AddConnectionUnsaved":
							draft := args[0].(map[string]values)
							uuid = draft["connection"]["uuid"].Value().(string)
							if !regexp.MustCompile(`^[a-f0-9]{8}-[a-f0-9]{4}-4[a-f0-9]{3}-[89ab][a-f0-9]{3}-[a-f0-9]{12}$`).MatchString(uuid) || ids[uuid] {
								t.Fatal("missing or reused UUID")
							}
							ids[uuid] = true
							checkDraft := func() {
								if p != manager+"/Settings" || len(args) != 1 || draft["connection"]["autoconnect"].Value() != false ||
									draft[wifiSetting+"-security"]["psk"].Value() != nil || string(draft[wifiSetting]["ssid"].Value().([]byte)) != "seenzus-gateway-"+uuid[:12] {
									t.Fatal("late creation could reveal credentials or activate a device")
								}
							}
							checkDraft()
							if scenario == "late-add" {
								lateAdd = checkDraft
							}
							if scenario == "lost-add-reply" || scenario == "late-add" {
								cancel()
								return &dbus.Call{Err: callCtx.Err()}
							}
							if scenario == "cancel-after-add" {
								cancel()
							}
							return call(path("/new"))
						case nm + ".Settings.Connection.UpdateUnsaved", nm + ".Settings.Connection.Update":
							settings := args[0].(map[string]values)
							connection := settings["connection"]
							persist := method == nm+".Settings.Connection.Update"
							if p != "/new" || connection["uuid"].Value() != uuid || connection["autoconnect"].Value() != persist || callCtx.Err() != nil ||
								settings[wifiSetting+"-security"]["psk"].Value() != "test only" || string(settings[wifiSetting]["ssid"].Value().([]byte)) != "sample" || persist != activated {
								t.Fatal("invalid update")
							}
							if !persist {
								configured = true
								if scenario == "cancel-after-secrets" {
									cancel()
								}
								return call()
							}
							saved = true
							if scenario == "lost-update-reply" {
								cancel()
								return &dbus.Call{Err: callCtx.Err()}
							}
							return call()
						case nm + ".ActivateConnection":
							if !configured || p != manager || args[0] != path("/new") || args[1] != path("/radio") || args[2] != path("/") || callCtx.Err() != nil {
								t.Fatal("invalid activation")
							}
							activated = true
							if scenario == "lost-activation-reply" {
								cancel()
								return &dbus.Call{Err: callCtx.Err()}
							}
							return call(path("/active"))
						case nm + ".Settings.GetConnectionByUuid":
							if _, ok := callCtx.Deadline(); !ok || callCtx.Err() != nil || p != manager+"/Settings" || args[0] != uuid || uuid == "" {
								t.Fatal("unscoped cleanup")
							}
							lookups++
							// Stall the retry until the cleanup deadline. Repeated instant
							// failures otherwise schedule the final retry and cancellation
							// for the same virtual instant, in unspecified order.
							if scenario == "late-add" && lookups == 2 {
								<-callCtx.Done()
								if callCtx.Err() != context.DeadlineExceeded {
									t.Fatal("expected cleanup timeout")
								}
								return &dbus.Call{Err: callCtx.Err()}
							}
							if (scenario == "late-add" || scenario == "lost-add-reply") && lookups == 1 {
								return &dbus.Call{Err: errDenied}
							}
							if scenario == "changed-path" {
								return call(path("/other"))
							}
							return call(path("/new"))
						case nm + ".Settings.Connection.Delete":
							if p != "/new" || lookups == 0 || callCtx.Err() != nil {
								t.Fatal("unsafe delete")
							}
							removed = true
							return call()
						}
						t.Fatal("unexpected operation", method)
						return nil
					}}
				}}
				err := n.connect(ctx, credentials{"sample", "test only"})
				if scenario == "late-add" {
					if lateAdd == nil || lookups != 2 || activated || configured {
						t.Fatal("activation or credentials escaped late add")
					}
					// Execute the queued creation only after the entire cleanup budget elapsed.
					lateAdd()
				}
				if uuid == "" || saved != (scenario == "success" || scenario == "lost-update-reply") || removed != (scenario != "success" && scenario != "changed-path" && scenario != "late-add") || (err == nil) != (scenario == "success") {
					t.Fatal("profile lifecycle")
				}
			})
		})
	}
}
