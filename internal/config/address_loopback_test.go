package config

import "testing"

func TestLoopbackControlURL(t *testing.T) {
	t.Setenv("SEENZUS_GATEWAY_TLS_CERT", "")
	for listen, want := range map[string]string{
		"LOCALHOST:9912":         "localhost:9912",
		"LocalHost:9933":         "localhost:9933",
		"[0:0:0:0:0:0:0:1]:9913": "[::1]:9913",
		"[0000:0000:0000:0000:0000:0000:0000:0001]:9914": "[::1]:9914",
		"[0::0001]:9915":          "[::1]:9915",
		"[::ffff:127.0.0.2]:9916": "127.0.0.2:9916",
		"127.2.3.4:9917":          "127.2.3.4:9917",
	} {
		got := Settings{Listen: listen}.ControlURL()
		if local, err := LocalURL(listen); err != nil || local != got {
			t.Errorf("local probe %q differs from dashboard %q", local, got)
		}
		if got != "http://"+want || ValidateURL(got) != nil {
			t.Errorf("%q yielded %q", listen, got)
		}
	}
	for _, listen := range []string{"localhost.invalid:9918", "192.168.1.1:9919", "[0:0:0:0:0:0:1:1]:9919"} {
		if ValidateURL(Settings{Listen: listen}.ControlURL()) == nil {
			t.Errorf("accepted %q", listen)
		}
	}
}
