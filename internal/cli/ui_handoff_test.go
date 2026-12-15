package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestPrivateBrowserHandoff(t *testing.T) {
	home := t.TempDir()
	ticket := strings.Repeat("ab", 32)
	target := "https://gateway.example/#ticket=" + ticket
	linkJSON, _ := json.Marshal(target)
	script := "location.replace(" + string(linkJSON) + ");"
	hash := sha256.Sum256([]byte(script))
	var mu sync.Mutex
	files := map[string]bool{}
	checkResource := func(resource string) error {
		t.Helper()
		if filepath.Dir(resource) != filepath.Join(home, handoffDir) || !handoffName.MatchString(filepath.Base(resource)) || strings.Contains(resource, ticket) {
			t.Error("platform opener received a credential or foreign path")
			return errors.New("bad resource")
		}
		data, e := os.ReadFile(resource)
		if e != nil {
			return e
		}
		for _, v := range []string{"<meta name=referrer content=no-referrer>", "default-src 'none'", "script-src 'sha256-" + base64.StdEncoding.EncodeToString(hash[:]) + "'", "<script>" + script + "</script>"} {
			if !bytes.Contains(data, []byte(v)) {
				t.Error("handoff page policy or target did not match")
			}
		}
		mu.Lock()
		defer mu.Unlock()
		if files[resource] {
			t.Error("path reused")
		}
		files[resource] = true
		return nil
	}
	schedule := func(root, name string) error {
		if home != root || !handoffName.MatchString(name) || strings.Contains(name, ticket) {
			return errors.New("invalid cleanup arguments")
		}
		if s, e := os.Stat(filepath.Join(root, handoffDir, name)); e != nil || s.Size() != 0 {
			return errors.New("sensitive contents preceded cleanup")
		}
		return nil
	}
	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := openHandoff(home, target, checkResource, schedule); err != nil {
				t.Errorf("launch failed: %v", err)
			}
		}()
	}
	wg.Wait()
	dir := filepath.Join(home, handoffDir)
	root, e := os.OpenRoot(dir)
	if e != nil {
		t.Fatal(e)
	}
	defer root.Close()
	testHandoffPermissions(t, dir, files)
	for file := range files {
		if result := expireHandoff(t.Context(), root, filepath.Base(file), time.Millisecond); result != 0 {
			t.Fatal("failed to expire a handoff")
		}
	}
	if err := openHandoff(home, target, func(string) error { return errors.New("opener failed") }, schedule); err == nil {
		t.Fatal("opener error lost")
	}
	if err := openHandoff(home, target, func(string) error { t.Fatal("opener invoked without cleanup"); return nil }, func(string, string) error { return errors.New("not scheduled") }); err == nil {
		t.Fatal("missing cleanup accepted")
	}
	names, e := os.ReadDir(dir)
	if e != nil || len(names) != 0 {
		t.Fatal("failed or expired handoff left material")
	}
	// Recovery after a power loss touches only old, exactly named handoffs.
	old := "open-" + strings.Repeat("c", 64) + ".html"
	unrelated := "human.html"
	for _, n := range []string{old, unrelated} {
		if e := os.WriteFile(filepath.Join(dir, n), []byte("expired fixture"), 0600); e != nil {
			t.Fatal(e)
		}
		past := time.Now().Add(-2 * handoffLifetime)
		if e := os.Chtimes(filepath.Join(dir, n), past, past); e != nil {
			t.Fatal(e)
		}
	}
	if e := sweepHandoffs(root); e != nil {
		t.Fatal(e)
	}
	if _, e := root.Stat(old); !errors.Is(e, os.ErrNotExist) {
		t.Fatal("stale handoff survived sweep")
	}
	if _, e := root.Stat(unrelated); e != nil {
		t.Fatal("unrelated file removed")
	}
}

func TestChromiumDashboardFileHandoff(t *testing.T) {
	executable := os.Getenv("SEENZUS_GATEWAY_CHROMIUM")
	if executable == "" {
		t.Skip("set SEENZUS_GATEWAY_CHROMIUM for the independent real-browser handoff check")
	}
	if _, e := exec.LookPath("node"); e != nil {
		t.Fatal("Node is required for the browser check")
	}
	repo, e := filepath.Abs("../..")
	if e != nil {
		t.Fatal(e)
	}
	expected := ""
	var mu sync.Mutex
	arrived := 0
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.URL.RequestURI() != "/" || r.Referer() != "" {
			t.Error("handoff sent a credential or referrer to the HTTP server")
			w.WriteHeader(400)
			return
		}
		arrived++
		w.Header().Set("Content-Type", "text/html")
		w.Write([]byte("<!doctype html><link rel=icon href='data:,'><title>Gateway fixture</title>"))
	}))
	defer gateway.Close()
	home := t.TempDir()
	profile := t.TempDir()
	expected = gateway.URL + "/#ticket=" + strings.Repeat("a", 64)
	launch := func(resource string) error {
		// The process receives only the local document path, browser path, and
		// private profile. The expected login link is checked by Go, not passed to Node.
		script := `
const {chromium}=require('./web/node_modules/playwright-core');
const {pathToFileURL}=require('node:url');
(async()=>{const ctx=await chromium.launchPersistentContext(process.argv[3],{
 headless:true,executablePath:process.argv[2],args:['--disable-background-networking','--no-first-run']});
try{const page=ctx.pages()[0];await page.goto(pathToFileURL(process.argv[1]).href,{waitUntil:'commit'});
 await page.waitForFunction(()=>location.protocol==='http:' && document.title==='Gateway fixture');
 process.stdout.write(JSON.stringify({destination:page.url(),referrer:await page.evaluate(()=>document.referrer)}));
}finally{await ctx.close()}})().catch(()=>{process.exitCode=1});`
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, "node", "-e", script, resource, executable, profile)
		cmd.Dir = repo
		body, err := cmd.Output()
		if err != nil {
			return errors.New("headless browser could not navigate handoff")
		}
		var observation struct{ Destination, Referrer string }
		if json.Unmarshal(body, &observation) != nil || observation.Destination != expected || observation.Referrer != "" {
			return errors.New("browser did not navigate privately to exact ticket")
		}
		return nil
	}
	if e := openHandoff(home, expected, launch, func(string, string) error { return nil }); e != nil {
		t.Fatal(e)
	}
	mu.Lock()
	defer mu.Unlock()
	if arrived == 0 {
		t.Fatal("gateway did not receive navigation")
	}
}
