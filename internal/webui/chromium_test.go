package webui

import (
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestChromiumXiaomiIconWithEmbeddedCSP(t *testing.T) {
	if os.Getenv("SEENZUS_GATEWAY_CHROMIUM") == "" {
		t.Skip("set SEENZUS_GATEWAY_CHROMIUM to run the real Chromium CSP check")
	}
	mux := http.NewServeMux()
	mux.Handle("/", New())
	proof := strings.Repeat("a", 64)
	mux.HandleFunc("/api/web/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		var data any
		switch r.URL.Path {
		case "/api/web/local-bootstrap":
			data = map[string]any{"scope": "admin", "proof": proof, "proof_expires_at": time.Now().Add(10 * time.Minute)}
		case "/api/web/me":
			if r.Header.Get("X-seenzus-gateway-Session-Proof") != proof {
				w.WriteHeader(401)
				json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": map[string]string{"code": "login_required"}})
				return
			}
			data = map[string]any{"scope": "admin"}
		case "/api/web/session":
			data = map[string]any{"stage": "xiaomi_login", "state": "pending", "kind": "integration", "domain": "xiaomi_home", "revision": 1, "regions": []any{map[string]string{"value": "cn", "label": "CN"}}}
		case "/api/web/icon/xiaomi_home":
			if r.Header.Get("X-seenzus-gateway-Session-Proof") != proof {
				w.WriteHeader(403)
				return
			}
			w.Header().Set("Content-Type", "image/png")
			icon := image.NewRGBA(image.Rect(0, 0, 32, 32))
			for p := range icon.Pix {
				icon.Pix[p] = 255
			}
			icon.Set(0, 0, color.RGBA{255, 105, 0, 255})
			if err := png.Encode(w, icon); err != nil {
				t.Error(err)
			}
			return
		default:
			http.NotFound(w, r)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"ok": true, "data": data})
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "node", "-e", `
 const {chromium}=require('./web/node_modules/playwright-core');
 const assert=require('node:assert/strict');
 (async()=>{
 const [url,dir]=process.argv.slice(1);
 const browser=await chromium.launchPersistentContext(dir,{executablePath:process.env.SEENZUS_GATEWAY_CHROMIUM,headless:true,args:['--disable-background-networking','--disable-breakpad','--disable-crash-reporter']});
 try {
 const page=browser.pages()[0],errors=[];
 page.on('console',m=>{if(/Content.Security.Policy|CSP|violates.*directive/i.test(m.text())) errors.push(m.text())});
 page.on('pageerror',e=>errors.push(e.message));
 await page.route('**/*',r=>{
 if(!r.request().url().startsWith(url+'/')){errors.push('nonlocal request');return r.abort()}
 return r.continue()
 });
 await page.addInitScript(()=>{window.violations=[];document.addEventListener('securitypolicyviolation',e=>window.violations.push(e.violatedDirective))});
 const image=page.waitForResponse(url+'/api/web/icon/xiaomi_home',{timeout:10000});
 const response=await page.goto(url+'/auth/csp-test');
 assert.match(response.headers()['content-security-policy'],/img-src 'self' blob:;/);
 assert.equal((await image).headers()['content-type'],'image/png');
 await page.waitForFunction(()=>{const i=document.querySelector('.auth-brand img');return i?.src.startsWith('blob:') && i.complete && i.naturalWidth>0},null,{timeout:8000});
 assert.deepEqual(errors,[]);
 assert.deepEqual(await page.evaluate(()=>window.violations),[]);
 console.log('embedded CSP, decoded PNG width',await page.locator('.auth-brand img').evaluate(i=>i.naturalWidth),'CSP/page errors=0');
 } finally {await browser.close()}
 })().catch(e=>{console.error(e);process.exitCode=1})
 `, server.URL, t.TempDir())
	cmd.Dir = "../.."
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v %s", err, output)
	}
	t.Log(string(output))
}
