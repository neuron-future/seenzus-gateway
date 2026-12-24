package engine

import "testing"

func TestBrokerSelectionOffline(t *testing.T) {
	root := t.TempDir()
	c := New(root, "", 2, 1883)
	e := BrokerEndpoint{Interface: "home", Address: "192.168.40.2", Port: 1883}
	list := func(int) []BrokerEndpoint { return []BrokerEndpoint{e} }
	if c.brokerHost(list) != "127.0.0.1" {
		t.Fatal("not loopback")
	}
	for _, ip := range []string{"0.0.0.0", "::", "::ffff:192.168.0.1", "127.0.0.1", "169.254.0.1", "224.0.0.1", "203.0.113.2", "host.invalid", "192.168.1.1:1883"} {
		bad := e
		bad.Address = ip
		if c.SaveBrokerSelection(bad) == nil {
			t.Fatal("unsafe selection", ip)
		}
	}
	if err := c.SaveBrokerSelection(e); err != nil {
		t.Fatal(err)
	}
	restarted := New(root, "", 2, 1883)
	if restarted.brokerHost(list) != e.Address {
		t.Fatal("lost explicit selection")
	}
	if restarted.brokerHost(func(int) []BrokerEndpoint { return nil }) != "127.0.0.1" {
		t.Fatal("stale address")
	}
	moved := e
	moved.Interface = "vpn"
	if restarted.brokerHost(func(int) []BrokerEndpoint { return []BrokerEndpoint{moved} }) != "127.0.0.1" {
		t.Fatal("wrong interface")
	}
	if New(root, "", 2, 2883).brokerHost(list) != "127.0.0.1" {
		t.Fatal("changed port")
	}
	staged := e
	staged.Pending = true
	if err := restarted.SaveBrokerSelection(staged); err != nil || restarted.brokerHost(list) != "127.0.0.1" {
		t.Fatal("unverified application reopened LAN")
	}
	if err := restarted.SaveBrokerSelection(BrokerEndpoint{}); err != nil || c.brokerHost(list) != "127.0.0.1" {
		t.Fatal("revoke")
	}
}

func TestBrokerDockerEndpoint(t *testing.T) {
	for _, endpoint := range []string{"unix:///var/run/docker.sock", "npipe:////./pipe/docker_engine"} {
		if !localDockerEndpoint(endpoint) {
			t.Fatal("unexpected local endpoint rejection")
		}
	}
	for _, endpoint := range []string{"", "tcp://127.0.0.1:2375", "tcp://other.invalid:2376", "ssh://other.invalid", "npipe:////other/pipe/docker_engine", "unix:////other/socket"} {
		if localDockerEndpoint(endpoint) {
			t.Fatal("unconfirmed Docker endpoint allowed")
		}
	}
}
