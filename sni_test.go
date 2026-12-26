// Copyright © 2026 Zlatko Čalušić
//
// Use of this source code is governed by an MIT-style license that can be found in the LICENSE file.

package main

import (
	"bufio"
	"bytes"
	"errors"
	"image"
	"image/color"
	"image/png"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/godbus/dbus/v5"
)

// waitTime bounds every wait for something to arrive over the bus, so a regression fails instead of hanging.
const waitTime = 5 * time.Second

// privateBus starts a D-Bus daemon of its own for the test and returns its address. The test is skipped where
// dbus-daemon isn't installed.
func privateBus(t *testing.T) string {
	t.Helper()

	daemon, err := exec.LookPath("dbus-daemon")
	if err != nil {
		t.Skip("dbus-daemon not installed")
	}

	dir := t.TempDir()
	config := filepath.Join(dir, "bus.conf")
	if err := os.WriteFile(config, []byte(`<!DOCTYPE busconfig PUBLIC "-//freedesktop//DTD D-Bus Bus Configuration 1.0//EN"
 "http://www.freedesktop.org/standards/dbus/1.0/busconfig.dtd">
<busconfig>
  <listen>unix:dir=`+dir+`</listen>
  <auth>EXTERNAL</auth>
  <policy context="default">
    <allow send_destination="*" eavesdrop="true"/>
    <allow eavesdrop="true"/>
    <allow own="*"/>
  </policy>
</busconfig>
`), 0o644); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(daemon, "--nofork", "--nopidfile", "--print-address", "--config-file="+config)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}

	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})

	address, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		t.Fatalf("no address from dbus-daemon: %v", err)
	}

	return strings.TrimSpace(address)
}

// connect opens a connection to the bus at address, closed when the test ends.
func connect(t *testing.T, address string) *dbus.Conn {
	t.Helper()

	conn, err := dbus.Connect(address)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = conn.Close() })

	return conn
}

// own makes conn the owner of a bus name.
func own(t *testing.T, conn *dbus.Conn, name string) {
	t.Helper()

	if reply, err := conn.RequestName(name, dbus.NameFlagDoNotQueue); err != nil || reply != dbus.RequestNameReplyPrimaryOwner {
		t.Fatalf("can't own %s: %v, %v", name, reply, err)
	}
}

// receive returns the next value from ch, failing the test if none comes in time.
func receive[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()

	select {
	case v := <-ch:
		return v
	case <-time.After(waitTime):
		t.Fatalf("no %s", what)
	}

	panic("unreachable")
}

// syncBuffer is a log destination that the tray's goroutine and the test can share.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.String()
}

// notificationServer records the notifications it's asked to show.
type notificationServer struct {
	got chan []any
}

//nolint:unparam // godbus needs the *dbus.Error result on exported methods
func (s notificationServer) Notify(appName string, replacesID uint32, appIcon, summary, body string, actions []string,
	hints map[string]dbus.Variant, timeout int32,
) (uint32, *dbus.Error) {
	s.got <- []any{appName, replacesID, appIcon, summary, body, actions, hints, timeout}

	return 1, nil
}

// startNotificationServer puts a notification server on the bus at address.
func startNotificationServer(t *testing.T, address string) notificationServer {
	t.Helper()

	conn := connect(t, address)
	server := notificationServer{got: make(chan []any, 10)}

	if err := conn.Export(server, "/org/freedesktop/Notifications", "org.freedesktop.Notifications"); err != nil {
		t.Fatal(err)
	}

	own(t, conn, "org.freedesktop.Notifications")

	return server
}

// fakeWatcher records the items registered with it.
type fakeWatcher struct {
	registered chan string
}

//nolint:unparam // godbus needs the *dbus.Error result on exported methods
func (w fakeWatcher) RegisterStatusNotifierItem(service string) *dbus.Error {
	w.registered <- service

	return nil
}

// startWatcher puts a StatusNotifierWatcher on the bus at address, on a connection of its own that's returned.
func startWatcher(t *testing.T, address string) (*dbus.Conn, fakeWatcher) {
	t.Helper()

	conn := connect(t, address)
	watcher := fakeWatcher{registered: make(chan string, 10)}

	if err := conn.Export(watcher, watcherPath, watcherInterface); err != nil {
		t.Fatal(err)
	}

	own(t, conn, watcherName)

	return conn, watcher
}

// testIcon has two sizes, 1×1 and 2×1.
var testIcon = []*image.NRGBA{
	{Pix: []byte{7, 8, 9, 255}, Stride: 4, Rect: image.Rect(0, 0, 1, 1)},
	{Pix: []byte{1, 2, 3, 255, 200, 100, 50, 128}, Stride: 8, Rect: image.Rect(0, 0, 2, 1)},
}

// testPixmaps is testIcon as the panel gets it.
var testPixmaps = []pixmap{
	{Width: 1, Height: 1, Data: []byte{255, 7, 8, 9}},
	{Width: 2, Height: 1, Data: []byte{255, 1, 2, 3, 128, 200, 100, 50}},
}

// testImageData is testIcon's largest size as the notification server gets it.
var testImageData = imageData{Width: 2, Height: 1, RowStride: 8, HasAlpha: true, BitsPerSample: 8, Channels: 4,
	Data: []byte{1, 2, 3, 255, 200, 100, 50, 128}}

// checkImage checks that a received notification carries testImageData, and nothing else, in its hints.
func checkImage(t *testing.T, notification []any) {
	t.Helper()

	hints, _ := notification[6].(map[string]dbus.Variant)

	v, ok := hints["image-data"]
	if !ok || len(hints) != 1 {
		t.Fatalf("hints %v, want only image-data", hints)
	}

	var got imageData
	if err := v.Store(&got); err != nil {
		t.Fatal(err)
	}

	if !reflect.DeepEqual(got, testImageData) {
		t.Errorf("image-data %v, want %v", got, testImageData)
	}
}

// TestImageDataSignature checks the type that's sent: godbus doesn't keep it for the receiver's hints.
func TestImageDataSignature(t *testing.T) {
	if got := dbus.MakeVariant(toImageData(testIcon[1])).Signature().String(); got != "(iiibiiay)" {
		t.Errorf("got %q", got)
	}
}

func TestToNRGBA(t *testing.T) {
	img := image.NewNRGBA(image.Rect(10, 20, 14, 22))
	img.SetNRGBA(11, 21, color.NRGBA{R: 1, G: 2, B: 3, A: 255})
	img.SetNRGBA(12, 21, color.NRGBA{R: 200, G: 100, B: 50, A: 128}) // half transparent: stays straight, not premultiplied

	// A part that's not at the origin, with gaps between its rows.
	if got := toNRGBA(img.SubImage(image.Rect(11, 21, 13, 22))); !reflect.DeepEqual(got, testIcon[1]) {
		t.Errorf("got %v, want %v", got, testIcon[1])
	}
}

func TestLoadIcon(t *testing.T) {
	var buf bytes.Buffer
	if err := png.Encode(&buf, testIcon[1]); err != nil {
		t.Fatal(err)
	}

	fsys := fstest.MapFS{"icon.png": {Data: buf.Bytes()}, "empty.png": {}}

	icon, err := loadIcon(fsys, "icon.png", "icon.png")
	if err != nil {
		t.Fatal(err)
	}

	if want := []*image.NRGBA{testIcon[1], testIcon[1]}; !reflect.DeepEqual(icon, want) {
		t.Errorf("got %v, want %v", icon, want)
	}

	if _, err := loadIcon(fsys, "icon.png", "missing.png"); err == nil {
		t.Error("no error for a missing file")
	}

	if _, err := loadIcon(fsys, "empty.png"); err == nil {
		t.Error("no error for a file that isn't a PNG")
	}
}

// TestEmbeddedIcon checks the icon that's built in.
func TestEmbeddedIcon(t *testing.T) {
	icon, err := loadIcon(iconFS, iconFiles...)
	if err != nil {
		t.Fatal(err)
	}

	sizes := make([]image.Point, 0, len(icon))
	for _, img := range icon {
		sizes = append(sizes, img.Rect.Size())
	}

	if want := []image.Point{{X: 24, Y: 24}, {X: 48, Y: 48}}; !reflect.DeepEqual(sizes, want) {
		t.Errorf("sizes %v, want %v", sizes, want)
	}
}

func TestSendNotification(t *testing.T) {
	address := privateBus(t)
	server := startNotificationServer(t, address)

	if err := sendNotification(connect(t, address), "Title", "Some text.", testImageData); err != nil {
		t.Fatal(err)
	}

	got := receive(t, server.got, "notification")
	checkImage(t, got)

	got[6] = nil // the hints, checked above
	want := []any{"update-notifier", uint32(0), "", "Title", "Some text.", []string{}, nil, int32(-1)}

	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %#v, want %#v", got, want)
	}
}

func TestSendNotificationWithoutServer(t *testing.T) {
	if err := sendNotification(connect(t, privateBus(t)), "Title", "Some text.", testImageData); err == nil {
		t.Error("no error without a notification server")
	}
}

func TestSNITray(t *testing.T) {
	address := privateBus(t)
	_, watcher := startWatcher(t, address)
	server := startNotificationServer(t, address)

	var logs syncBuffer
	tray, _, err := newSNITray(connect(t, address), testIcon, log.New(&logs, "", 0))
	if err != nil {
		t.Fatal(err)
	}

	if got := receive(t, watcher.registered, "registration"); got != tray.name {
		t.Errorf("registered %q, want %q", got, tray.name)
	}

	// The panel's side: read the properties and watch the signals.
	panel := connect(t, address)
	item := panel.Object(tray.name, sniPath)

	property := func(name string, value any) {
		t.Helper()

		v, err := item.GetProperty(sniInterface + "." + name)
		if err != nil {
			t.Fatal(err)
		}

		if err := v.Store(value); err != nil {
			t.Fatal(err)
		}
	}

	if err := panel.AddMatchSignal(dbus.WithMatchInterface(sniInterface)); err != nil {
		t.Fatal(err)
	}

	signals := make(chan *dbus.Signal, 10)
	panel.Signal(signals)

	nextSignal := func(name string, body ...any) {
		t.Helper()

		sig := receive(t, signals, name+" signal")
		if sig.Name != sniInterface+"."+name || !reflect.DeepEqual(sig.Body, body) {
			t.Errorf("got signal %s %v, want %s %v", sig.Name, sig.Body, name, body)
		}
	}

	var status, id string
	var icon []pixmap
	var tip toolTip

	property("Status", &status)
	property("Id", &id)
	property("IconPixmap", &icon)

	if status != statusPassive || id != "update-notifier" || !reflect.DeepEqual(icon, testPixmaps) {
		t.Errorf("starts with status %q, id %q, icon %v", status, id, icon)
	}

	tray.show()
	nextSignal("NewStatus", statusActive)
	tray.show() // no change, no signal: the next one is the tooltip's
	tray.setTooltip("3 updates available")
	nextSignal("NewToolTip")

	property("Status", &status)
	property("ToolTip", &tip)

	if status != statusActive || tip.Title != "3 updates available" {
		t.Errorf("shown with status %q, tooltip %+v", status, tip)
	}

	tray.hide()
	nextSignal("NewStatus", statusPassive)
	property("Status", &status)

	if status != statusPassive {
		t.Errorf("hidden with status %q", status)
	}

	// Clicks are accepted and do nothing.
	if err := item.Call(sniInterface+".Activate", 0, int32(1), int32(2)).Err; err != nil {
		t.Errorf("Activate: %v", err)
	}

	var xml string
	if err := item.Call("org.freedesktop.DBus.Introspectable.Introspect", 0).Store(&xml); err != nil {
		t.Fatal(err)
	}

	for _, want := range []string{sniInterface, "NewStatus", `name="Status"`, "Activate"} {
		if !strings.Contains(xml, want) {
			t.Errorf("introspection lacks %q:\n%s", want, xml)
		}
	}

	tray.notify("There are 3 updates ready to install.")

	got := receive(t, server.got, "notification")
	checkImage(t, got)

	if got[3] != notifyTitle || got[4] != "There are 3 updates ready to install." {
		t.Errorf("notification %v", got)
	}

	if logs.String() != "" {
		t.Errorf("logged %q", logs.String())
	}
}

func TestSNITrayWaitsForWatcher(t *testing.T) {
	address := privateBus(t)

	var logs syncBuffer
	tray, _, err := newSNITray(connect(t, address), testIcon, log.New(&logs, "", 0))
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(logs.String(), "can't show the tray icon, waiting for a panel") {
		t.Errorf("logged %q", logs.String())
	}

	// A panel starts after the app.
	conn, watcher := startWatcher(t, address)
	if got := receive(t, watcher.registered, "registration"); got != tray.name {
		t.Errorf("registered %q, want %q", got, tray.name)
	}

	// The panel restarts.
	_ = conn.Close()
	_, watcher = startWatcher(t, address)
	if got := receive(t, watcher.registered, "registration after a restart"); got != tray.name {
		t.Errorf("registered %q, want %q", got, tray.name)
	}

	if n := strings.Count(logs.String(), "\n"); n != 1 {
		t.Errorf("logged %d lines, want 1: %q", n, logs.String())
	}
}

func TestSNITrayNotifyFailureIsLogged(t *testing.T) {
	address := privateBus(t)
	startWatcher(t, address)

	var logs syncBuffer
	tray, _, err := newSNITray(connect(t, address), testIcon, log.New(&logs, "", 0))
	if err != nil {
		t.Fatal(err)
	}

	tray.notify("There is 1 update ready to install.")

	if !strings.Contains(logs.String(), "can't show a notification") {
		t.Errorf("logged %q", logs.String())
	}
}

func TestSNITrayLost(t *testing.T) {
	address := privateBus(t)
	conn := connect(t, address)

	_, lost, err := newSNITray(conn, testIcon, log.New(&syncBuffer{}, "", 0))
	if err != nil {
		t.Fatal(err)
	}

	_ = conn.Close()
	receive(t, lost, "notice of the lost connection")
}

func TestLoop(t *testing.T) {
	stop := make(chan struct{})
	ticks := 0

	err := loop(func() {
		ticks++
		if ticks == 3 {
			close(stop)
		}
	}, time.Millisecond, time.Millisecond, stop)

	// A tick may already be due when stop closes, and select picks either.
	if !errors.Is(err, errBusLost) || ticks < 3 {
		t.Errorf("got %v after %d ticks, want %v after at least 3", err, ticks, errBusLost)
	}
}

func TestLoopStopsBeforeFirstTick(t *testing.T) {
	stop := make(chan struct{})
	close(stop)

	done := make(chan error, 1)
	go func() { done <- loop(func() { t.Error("ticked") }, time.Hour, time.Hour, stop) }()

	if err := receive(t, done, "return from loop"); !errors.Is(err, errBusLost) {
		t.Errorf("got %v, want %v", err, errBusLost)
	}
}
