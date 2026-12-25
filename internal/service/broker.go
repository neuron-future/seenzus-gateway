package service

import (
	"context"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha512"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/engine"
)

type brokerAuth struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

var userName = regexp.MustCompile("^[A-Za-z0-9_-]{1,80}$")

func brokerCredentials(c *engine.Client) (brokerAuth, error) {
	var a brokerAuth
	err := config.ReadPrivate(c.Root, "mqtt.json", &a)
	if errors.Is(err, os.ErrNotExist) {
		user, e := config.Random()
		if e != nil {
			return a, e
		}
		p, e := config.Random()
		if e != nil {
			return a, e
		}
		a = brokerAuth{"seenzus-gateway-" + user[:12], p}
		err = config.WritePrivate(c.Root, "mqtt.json", a)
	}
	if err != nil {
		return a, err
	}
	if !userName.MatchString(a.Username) || a.Password == "" {
		return a, errors.New("invalid local MQTT credentials")
	}
	return a, nil
}

const updatePasswords = `set -eu
umask 077
IFS= read -r user
IFS= read -r record
dst=/mosquitto/data/passwords
tmp=$(mktemp /mosquitto/data/.passwords.XXXXXXXX)
trap 'rm -f "$tmp"' EXIT
if test -f "$dst"; then
  awk -F: -v u="$user" '$1 != u' "$dst" > "$tmp"
fi
printf '%s\n' "$record" >> "$tmp"
if [ "$(id -u)" = 0 ]; then chown mosquitto:mosquitto "$tmp"; fi
chmod 600 "$tmp"
mv -f "$tmp" "$dst"`

func prepareBroker(ctx context.Context, c *engine.Client) (brokerAuth, error) {
	a, err := brokerCredentials(c)
	if err != nil {
		return a, err
	}
	if err = os.MkdirAll(filepath.Join(c.Root, "mosquitto"), 0700); err != nil {
		return a, err
	}
	return a, writeBrokerAccount(ctx, c, a)
}

func writeBrokerAccount(ctx context.Context, c *engine.Client, a brokerAuth) error {
	record, err := passwordRecord(a)
	if err != nil {
		return err
	}
	owner := engine.DataOwner()
	if owner == "" {
		owner = "0"
	}
	_, err = c.ComposeInput(ctx, strings.NewReader(record), []string{"mosquitto"}, "run", "--rm", "--no-deps", "-T", "--user", owner, "--entrypoint", "sh", "mosquitto", "-ec", updatePasswords)
	return err
}
func passwordRecord(a brokerAuth) (string, error) {
	// Native mosquitto SHA512-PBKDF2 record. Only the salted verifier crosses
	// Docker's stdin; plaintext stays inside the process and its private store.
	var salt [12]byte
	if _, err := rand.Read(salt[:]); err != nil {
		return "", err
	}
	const iterations = 20000
	key, err := pbkdf2.Key(sha512.New, a.Password, salt[:], iterations, 64)
	if err != nil {
		return "", err
	}
	enc := base64.StdEncoding.EncodeToString
	record := fmt.Sprintf("%s:$7$%d$%s$%s", a.Username, iterations, enc(salt[:]), enc(key))
	return a.Username + "\n" + record + "\n", nil
}

func prepareZigbee(c *engine.Client) error {
	dir := filepath.Join(c.Root, "zigbee2mqtt")
	if err := config.RestrictDir(dir); err != nil {
		return err
	}
	path := filepath.Join(dir, "configuration.yaml")
	if _, err := os.Lstat(path); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	a, err := brokerCredentials(c)
	if err != nil {
		return err
	}
	content := "version: 4\nmqtt:\n  server: mqtt://mosquitto:1883\n  user: " + strconv.Quote(a.Username) + "\n  password: " + strconv.Quote(a.Password) + "\nserial:\n  port: /dev/ttyACM0\nhomeassistant:\n  enabled: true\n"
	f, err := os.CreateTemp(dir, ".configuration-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.WriteString(content)
	if err == nil {
		err = f.Sync()
	}
	ce := f.Close()
	if err != nil {
		return err
	}
	if ce != nil {
		return ce
	}
	if err = os.Link(f.Name(), path); errors.Is(err, os.ErrExist) {
		return nil
	}
	return err
}
