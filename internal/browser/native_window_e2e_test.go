package browser

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestNativeWindowRelaunchE2E drives real Chrome through a mirrored → native
// → mirrored round trip. It opens a visible window on the desktop, so it only
// runs when TANDEM_NATIVE_WINDOW_E2E=1.
func TestNativeWindowRelaunchE2E(t *testing.T) {
	if os.Getenv("TANDEM_NATIVE_WINDOW_E2E") != "1" {
		t.Skip("set TANDEM_NATIVE_WINDOW_E2E=1 to open a real desktop window")
	}
	checked := make(chan string, 4)
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/check" {
			checked <- r.Header.Get("Cookie")
		}
		if r.URL.Query().Get("set") != "" {
			http.SetCookie(w, &http.Cookie{Name: "carried", Value: "yes", Path: "/", MaxAge: 3600})
		}
		_, _ = w.Write([]byte("<title>e2e</title>cookie=" + r.Header.Get("Cookie")))
	}))
	defer site.Close()
	d := NewLocalDriver(LocalConfig{UserDataRoot: t.TempDir()})
	if !d.NativeWindowAvailable() {
		t.Skip("no desktop session")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	const id = "e2e"
	defer d.Teardown(context.Background(), id)
	res, err := d.Provision(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodPut, res.CDPURL+"/json/new?"+site.URL+"/page?set=1", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	time.Sleep(2 * time.Second)

	for _, native := range []bool{true, false} {
		urls, err := d.Suspend(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if !containsPrefix(urls, site.URL+"/page") {
			t.Fatalf("suspend lost the page: %v", urls)
		}
		d.SetWindowMode(id, native)
		if _, err := d.Provision(ctx, id); err != nil {
			t.Fatal(err)
		}
		cmdline, _ := os.ReadFile("/proc/" + itoa(d.PID(id)) + "/cmdline")
		args := strings.ReplaceAll(string(cmdline), "\x00", " ")
		if native == strings.Contains(args, "--disable-gpu") || native != !strings.Contains(args, "--ozone-platform=x11") {
			t.Fatalf("native=%v launched with %s", native, args)
		}
		if err := d.RestorePages(ctx, id, urls); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Second)
		targets, err := listCDPTargets(ctx, d.handles[id].cdpURL)
		if err != nil {
			t.Fatal(err)
		}
		var pages []string
		for _, target := range targets {
			if target.Type == "page" {
				pages = append(pages, target.URL)
			}
		}
		if !containsPrefix(pages, site.URL+"/page") || containsPrefix(pages, "about:blank") {
			t.Fatalf("native=%v pages after relaunch: %v", native, pages)
		}
	}
	// The profile (and its cookie) survived both relaunches.
	req, _ = http.NewRequestWithContext(ctx, http.MethodPut, d.handles[id].cdpURL+"/json/new?"+site.URL+"/check", nil)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	select {
	case cookie := <-checked:
		if !strings.Contains(cookie, "carried=yes") {
			t.Fatalf("cookie lost across relaunches: %q", cookie)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("check page never loaded")
	}
}

func containsPrefix(values []string, prefix string) bool {
	for _, v := range values {
		if strings.HasPrefix(v, prefix) {
			return true
		}
	}
	return false
}

func itoa(n int) string { return strconv.Itoa(n) }
