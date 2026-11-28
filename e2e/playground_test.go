// Package e2e drives the fwimg playground in a real, headless Chromium: the page
// is served from a built site, a fixture ELF is uploaded through the file input,
// every output format is picked, the download is taken from the browser's own
// download machinery, and its bytes are compared with what the native fwimg
// writes for the same input.
//
// It needs three things, all from the environment (a test that cannot find them
// fails when E2E_REQUIRE=1, as CI sets, and skips otherwise):
//
//	E2E_SITE    the directory that holds fwimg-playground/ (the Hugo output, public/)
//	E2E_FWIMG   the native fwimg, at the release the playground is pinned to
//	E2E_CHROME  a Chromium or Chrome executable
//
// E2E_NO_SANDBOX=1 passes --no-sandbox (a container or a runner without user
// namespaces). Nothing leaves the machine: Chromium resolves nothing but
// 127.0.0.1 (--host-resolver-rules), and the test fails on any request to
// another origin or any request that carries a body.
package e2e

import (
	"bytes"
	"context"
	"debug/elf"
	"encoding/binary"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chromedp/cdproto/browser"
	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/chromedp"
)

func need(t *testing.T, name string) string {
	t.Helper()
	v := os.Getenv(name)
	if v == "" {
		if os.Getenv("E2E_REQUIRE") == "1" {
			t.Fatalf("%s is not set and E2E_REQUIRE=1", name)
		}
		t.Skipf("%s is not set", name)
	}
	return v
}

// fixture is a little-endian ELF32 ARM executable with two loadable segments of
// n bytes, 64 MiB apart in address, the shape of a flash and a RAM image.
func fixture(n int) []byte {
	const hdr, phsz, off = 52, 32, 0x1000
	var b bytes.Buffer
	le := binary.LittleEndian
	e := make([]byte, off)
	copy(e, []byte{0x7f, 'E', 'L', 'F', 1, 1, 1})
	le.PutUint16(e[16:], uint16(elf.ET_EXEC))
	le.PutUint16(e[18:], uint16(elf.EM_ARM))
	le.PutUint32(e[20:], 1)
	le.PutUint32(e[24:], 0x08000000) // entry
	le.PutUint32(e[28:], hdr)        // phoff
	le.PutUint16(e[40:], hdr)
	le.PutUint16(e[42:], phsz)
	le.PutUint16(e[44:], 2)
	for i, addr := range []uint32{0x08000000, 0x0c000000} {
		p := e[hdr+i*phsz:]
		le.PutUint32(p[0:], uint32(elf.PT_LOAD))
		le.PutUint32(p[4:], uint32(off+i*n))
		le.PutUint32(p[8:], addr)
		le.PutUint32(p[12:], addr)
		le.PutUint32(p[16:], uint32(n))
		le.PutUint32(p[20:], uint32(n))
		le.PutUint32(p[24:], uint32(elf.PF_R|elf.PF_X))
		le.PutUint32(p[28:], 4)
	}
	b.Write(e)
	x := uint32(12345)
	for i := 0; i < 2*n; i++ {
		x ^= x << 13
		x ^= x >> 17
		x ^= x << 5
		if i%4 == 0 {
			b.WriteByte(byte(x))
		} else {
			b.WriteByte(byte(i))
		}
	}
	return b.Bytes()
}

// guard records what the page asks for. Nothing but the playground's own files
// may be requested, and nothing may be sent.
type guard struct {
	mu     sync.Mutex
	origin string
	urls   []string
	bad    []string
}

func (g *guard) event(ev any) {
	r, ok := ev.(*network.EventRequestWillBeSent)
	if !ok {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	u := r.Request.URL
	g.urls = append(g.urls, u)
	if !strings.HasPrefix(u, g.origin+"/") && !strings.HasPrefix(u, "blob:"+g.origin+"/") && !strings.HasPrefix(u, "data:") {
		g.bad = append(g.bad, "request to another origin: "+u)
	}
	if r.Request.Method != "GET" || r.Request.HasPostData {
		g.bad = append(g.bad, "request with a body or not a GET: "+r.Request.Method+" "+u)
	}
}

// nativeRun runs the native fwimg in dir and returns the bytes it wrote.
func nativeRun(t *testing.T, bin, dir string, args ...string) []byte {
	t.Helper()
	c := exec.Command(bin, args...)
	c.Dir = dir
	if out, err := c.CombinedOutput(); err != nil {
		t.Fatalf("native fwimg %v: %v\n%s", args, err, out)
	}
	b, err := os.ReadFile(filepath.Join(dir, "native.out"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, "native.out")); err != nil {
		t.Fatal(err)
	}
	return b
}

func TestPlayground(t *testing.T) {
	site := need(t, "E2E_SITE")
	native := need(t, "E2E_FWIMG")
	chrome := need(t, "E2E_CHROME")
	if _, err := os.Stat(filepath.Join(site, "fwimg-playground", "fwimg.wasm")); err != nil {
		t.Fatalf("the site has no playground: %v", err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.FileServer(http.Dir(site))}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	origin := "http://" + ln.Addr().String()

	work := t.TempDir()
	in := filepath.Join(work, "fw.elf")
	if err := os.WriteFile(in, fixture(64<<10), 0o644); err != nil {
		t.Fatal(err)
	}
	dl := filepath.Join(work, "downloads")
	if err := os.Mkdir(dl, 0o755); err != nil {
		t.Fatal(err)
	}

	opts := append(chromedp.DefaultExecAllocatorOptions[:],
		chromedp.ExecPath(chrome),
		chromedp.Flag("host-resolver-rules", "MAP * ~NOTFOUND , EXCLUDE 127.0.0.1"),
		chromedp.UserDataDir(filepath.Join(work, "profile")),
	)
	if os.Getenv("E2E_NO_SANDBOX") == "1" {
		opts = append(opts, chromedp.Flag("no-sandbox", true))
	}
	allocCtx, cancelAlloc := chromedp.NewExecAllocator(context.Background(), opts...)
	defer cancelAlloc()
	ctx, cancel := chromedp.NewContext(allocCtx)
	defer cancel()

	g := &guard{origin: origin}
	if err := chromedp.Listen(ctx, g.event); err != nil {
		t.Fatal(err)
	}
	// The downloads end here, named by their GUID.
	var dmu sync.Mutex
	done := map[string]chan struct{}{}
	doneCh := func(guid string) chan struct{} {
		dmu.Lock()
		defer dmu.Unlock()
		if done[guid] == nil {
			done[guid] = make(chan struct{})
		}
		return done[guid]
	}
	guids := make(chan string, 16)
	if err := chromedp.ListenBrowser(ctx, func(ev any) {
		switch e := ev.(type) {
		case *browser.EventDownloadWillBegin:
			guids <- e.GUID
		case *browser.EventDownloadProgress:
			if e.State == browser.DownloadProgressStateCompleted {
				close(doneCh(e.GUID))
			}
		}
	}); err != nil {
		t.Fatal(err)
	}

	yes := true
	if _, err := chromedp.CallBrowser(ctx, browser.SetDownloadBehavior, browser.SetDownloadBehaviorParams{
		Behavior: browser.SetDownloadBehaviorBehaviorAllowAndName, DownloadPath: dl, EventsEnabled: &yes,
	}); err != nil {
		t.Fatalf("download behavior: %v", err)
	}
	if _, err := chromedp.Call(ctx, network.Enable, network.EnableParams{}); err != nil {
		t.Fatalf("network.enable: %v", err)
	}

	step := func(timeout time.Duration) (context.Context, context.CancelFunc) {
		return context.WithTimeout(ctx, timeout)
	}
	// The page loads and its worker compiles the module.
	c, cc := step(45 * time.Second)
	if err := chromedp.Do(c,
		chromedp.Navigate(origin+"/fwimg-playground/index.html"),
		chromedp.WaitEnabled(chromedp.ID("convert")),
	); err != nil {
		cc()
		st, _ := chromedp.Run(ctx, chromedp.Evaluate[string](`document.getElementById("status").textContent`))
		// Why the worker died: a second one, from the same script, says so.
		probe, _ := chromedp.Run(ctx, chromedp.Evaluate[string](
			`new Promise((ok) => { const w = new Worker("worker.js"); w.onerror = (e) => ok(e.message + " at " + e.filename + ":" + e.lineno); w.onmessage = (e) => ok("message " + e.data.type); w.postMessage({type: "init"}); setTimeout(() => ok("no answer"), 20000); })`,
			chromedp.EvalAwaitPromise))
		g.mu.Lock()
		defer g.mu.Unlock()
		t.Fatalf("the playground did not become ready: %v; status %q; worker probe %q; requests %v; refused %v", err, st, probe, g.urls, g.bad)
	}
	cc()

	text := func(id string) string {
		c, cc := step(30 * time.Second)
		defer cc()
		s, err := chromedp.Run(c, chromedp.Text(chromedp.ID(id)))
		if err != nil {
			t.Fatalf("text %s: %v", id, err)
		}
		return s
	}

	// Every format: the page's downloaded bytes are the native bytes.
	cases := []struct {
		format string
		fields map[string]string // page field -> value
		native []string          // native flags beyond -O
	}{
		{"binary", nil, nil},
		{"ihex", nil, nil},
		{"srec", map[string]string{"imgname": "e2e"}, []string{"--name=e2e"}},
		{"uimage", map[string]string{"load": "0x80000", "entry": "0x80000"}, []string{"--load=0x80000", "--entry=0x80000"}},
		{"uf2", map[string]string{"uf2Family": "RP2040"}, []string{"--uf2-family=RP2040"}},
		{"verilog", nil, nil},
	}
	for _, tc := range cases {
		t.Run(tc.format, func(t *testing.T) {
			want := nativeRun(t, native, work, append([]string{"-O", tc.format, "--max-size=134217728", "-o", "native.out"}, append(tc.native, "fw.elf")...)...)

			c, cc := step(2 * time.Minute)
			defer cc()
			acts := []chromedp.Action[chromedp.Void]{
				// The previous conversion's info runs are still going while its
				// download is offered; Convert is disabled until they end.
				chromedp.WaitEnabled(chromedp.ID("convert")),
				chromedp.SetValue(chromedp.ID("format"), tc.format),
				chromedp.SetUploadFiles(chromedp.ID("file"), []string{in}),
			}
			// Every case starts from empty fields: a value left by the previous
			// one would reach this conversion.
			// (Some are hidden for other formats, so they are cleared by script.)
			if _, err := chromedp.Run(c, chromedp.Evaluate[bool](`["imgname", "load", "entry", "uf2Family"].forEach((id) => { document.getElementById(id).value = ""; }) || true`)); err != nil {
				t.Fatal(err)
			}
			for id, v := range tc.fields {
				acts = append(acts, chromedp.SetValue(chromedp.ID(id), v))
			}
			acts = append(acts, chromedp.Click(chromedp.ID("convert")))
			if err := chromedp.Do(c, acts...); err != nil {
				t.Fatal(err)
			}
			// The download link appears when the output is there.
			if _, err := chromedp.Run(c, chromedp.Poll[bool](`!document.getElementById("download").hidden && /^Download /.test(document.getElementById("download").textContent)`)); err != nil {
				t.Fatalf("no download link: %v; status %q; messages %q", err, text("status"), text("stderr"))
			}
			if err := chromedp.Do(c, chromedp.Click(chromedp.ID("download"))); err != nil {
				t.Fatal(err)
			}
			var guid string
			select {
			case guid = <-guids:
			case <-c.Done():
				t.Fatal("the browser started no download")
			}
			select {
			case <-doneCh(guid):
			case <-c.Done():
				t.Fatal("the download did not complete")
			}
			got, err := os.ReadFile(filepath.Join(dl, guid))
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, want) {
				t.Fatalf("-O %s: the browser's file is %d bytes, native fwimg wrote %d, and they differ", tc.format, len(got), len(want))
			}
			if a := text("args"); !strings.Contains(a, "--output-target="+tc.format) {
				t.Errorf("the page shows the command %q, not -O %s", a, tc.format)
			}
			t.Logf("-O %s: %d bytes, identical to native fwimg", tc.format, len(got))
		})
	}

	// The input is described by `fwimg info` once the conversion's infos finish.
	t.Run("info", func(t *testing.T) {
		c, cc := step(time.Minute)
		defer cc()
		if _, err := chromedp.Run(c, chromedp.Poll[bool](`document.getElementById("info").textContent.includes("sha256")`)); err != nil {
			t.Fatalf("no info: %v; info %q", err, text("info"))
		}
	})

	// A refusal is shown, with no download.
	t.Run("refusal", func(t *testing.T) {
		junk := filepath.Join(work, "junk.bin")
		if err := os.WriteFile(junk, []byte("not a firmware image"), 0o644); err != nil {
			t.Fatal(err)
		}
		c, cc := step(time.Minute)
		defer cc()
		if err := chromedp.Do(c,
			chromedp.SetValue(chromedp.ID("inputFormat"), "elf"),
			chromedp.SetUploadFiles(chromedp.ID("file"), []string{junk}),
			chromedp.Click(chromedp.ID("convert")),
		); err != nil {
			t.Fatal(err)
		}
		if _, err := chromedp.Run(c, chromedp.Poll[bool](`document.getElementById("status").className === "error"`)); err != nil {
			t.Fatalf("no error shown: %v; status %q", err, text("status"))
		}
		if hidden, err := chromedp.Run(c, chromedp.Evaluate[bool](`document.getElementById("download").hidden`)); err != nil || !hidden {
			t.Fatalf("a download is offered for a refused conversion (hidden=%v, err=%v)", hidden, err)
		}
	})

	g.mu.Lock()
	defer g.mu.Unlock()
	for _, b := range g.bad {
		t.Error(b)
	}
	if len(g.urls) == 0 {
		t.Error("the guard saw no request: it is not listening")
	}
	fmt.Fprintf(os.Stderr, "e2e: %d requests, all to %s\n", len(g.urls), origin)
}
