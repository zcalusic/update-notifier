// Copyright © 2026 Zlatko Čalušić
//
// Use of this source code is governed by an MIT-style license that can be found in the LICENSE file.

package main

import (
	"context"
	"fmt"
	"image"
	"image/draw"
	"image/png"
	"log"
	"os"
	"time"

	"github.com/godbus/dbus/v5"
	"github.com/godbus/dbus/v5/introspect"
	"github.com/godbus/dbus/v5/prop"
)

// The StatusNotifierItem protocol, as implemented by the panels of KDE, Xfce, LXQt, Cinnamon, waybar and others.
const (
	sniInterface     = "org.kde.StatusNotifierItem"
	sniPath          = dbus.ObjectPath("/StatusNotifierItem")
	watcherName      = "org.kde.StatusNotifierWatcher"
	watcherPath      = dbus.ObjectPath("/StatusNotifierWatcher")
	watcherInterface = "org.kde.StatusNotifierWatcher"

	statusActive  = "Active"
	statusPassive = "Passive" // the panel hides the icon

	callTimeout = 10 * time.Second
)

// pixmap is an image in the form the protocol carries it: ARGB32 in network byte order.
type pixmap struct {
	Width, Height int32
	Data          []byte
}

// toolTip is the protocol's (sa(iiay)ss) tooltip.
type toolTip struct {
	IconName string
	Icon     []pixmap
	Title    string
	Text     string
}

// loadPixmaps reads PNG files, one pixmap each.
func loadPixmaps(files ...string) ([]pixmap, error) {
	pixmaps := make([]pixmap, 0, len(files))

	for _, file := range files {
		f, err := os.Open(file) //nolint:gosec // G304: the paths are the app's icon constants
		if err != nil {
			return nil, err
		}

		img, err := png.Decode(f)
		_ = f.Close()

		if err != nil {
			return nil, fmt.Errorf("%s: %w", file, err)
		}

		pixmaps = append(pixmaps, toPixmap(img))
	}

	return pixmaps, nil
}

// toPixmap converts an image to straight (not premultiplied) ARGB32 in network byte order.
func toPixmap(img image.Image) pixmap {
	b := img.Bounds()
	nrgba := image.NewNRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	draw.Draw(nrgba, nrgba.Bounds(), img, b.Min, draw.Src)

	data := make([]byte, 0, len(nrgba.Pix))
	for i := 0; i < len(nrgba.Pix); i += 4 {
		p := nrgba.Pix[i : i+4 : i+4]
		data = append(data, p[3], p[0], p[1], p[2])
	}

	return pixmap{Width: int32(b.Dx()), Height: int32(b.Dy()), Data: data} //nolint:gosec // G115: icon sizes fit in int32
}

// sniItem answers the panel's calls on the item. Clicks do nothing.
type sniItem struct{}

func (sniItem) Activate(_, _ int32) *dbus.Error          { return nil }
func (sniItem) SecondaryActivate(_, _ int32) *dbus.Error { return nil }
func (sniItem) ContextMenu(_, _ int32) *dbus.Error       { return nil }
func (sniItem) Scroll(_ int32, _ string) *dbus.Error     { return nil }

// sniTray is a tray icon shown through the StatusNotifierItem protocol, with notifications sent to the desktop's
// notification server, both on one session bus connection. Hiding sets the item's status to Passive, so it stays
// registered with the panel. Its methods are called from one goroutine; the panel reads the properties from godbus's
// (prop locks them).
type sniTray struct {
	conn   *dbus.Conn
	name   string // our bus name, as registered with the watcher
	props  *prop.Properties
	logger *log.Logger
	status string // as last set

	unregistered bool // registering failed, and that has been logged; only register touches it
}

// newSNITray puts an item on conn, hidden, and registers it with the panel, now and whenever the panel's watcher
// starts again. The returned channel is closed when the connection is lost.
func newSNITray(conn *dbus.Conn, icon []pixmap, logger *log.Logger) (*sniTray, <-chan struct{}, error) {
	t := &sniTray{
		conn:   conn,
		name:   fmt.Sprintf("org.kde.StatusNotifierItem-%d-1", os.Getpid()),
		logger: logger,
		status: statusPassive,
	}

	constant := func(v any) *prop.Prop { return &prop.Prop{Value: v, Emit: prop.EmitFalse} }

	props, err := prop.Export(conn, sniPath, prop.Map{sniInterface: {
		"Category":   constant("SystemServices"),
		"Id":         constant("update-notifier"),
		"Title":      constant("update-notifier"),
		"Status":     constant(statusPassive),
		"WindowId":   constant(int32(0)),
		"IconName":   constant(""),
		"IconPixmap": constant(icon),
		"ToolTip":    constant(toolTip{Icon: []pixmap{}, Title: "update-notifier"}),
		"ItemIsMenu": constant(false),
	}})
	if err != nil {
		return nil, nil, err
	}

	t.props = props

	if err := conn.Export(sniItem{}, sniPath, sniInterface); err != nil {
		return nil, nil, err
	}

	node := &introspect.Node{
		Name: string(sniPath),
		Interfaces: []introspect.Interface{
			introspect.IntrospectData,
			prop.IntrospectData,
			{
				Name:       sniInterface,
				Methods:    introspect.Methods(sniItem{}),
				Properties: props.Introspection(sniInterface),
				Signals: []introspect.Signal{
					{Name: "NewToolTip"},
					{Name: "NewStatus", Args: []introspect.Arg{{Name: "status", Type: "s"}}},
				},
			},
		},
	}
	if err := conn.Export(introspect.NewIntrospectable(node), sniPath, "org.freedesktop.DBus.Introspectable"); err != nil {
		return nil, nil, err
	}

	if reply, err := conn.RequestName(t.name, dbus.NameFlagDoNotQueue); err != nil {
		return nil, nil, err
	} else if reply != dbus.RequestNameReplyPrimaryOwner {
		return nil, nil, fmt.Errorf("can't own the bus name %s", t.name)
	}

	// Watch for the watcher before the first registration, so a watcher that starts in between isn't missed.
	if err := conn.AddMatchSignal(
		dbus.WithMatchSender("org.freedesktop.DBus"),
		dbus.WithMatchInterface("org.freedesktop.DBus"),
		dbus.WithMatchMember("NameOwnerChanged"),
		dbus.WithMatchArg(0, watcherName),
	); err != nil {
		return nil, nil, err
	}

	signals := make(chan *dbus.Signal, 10)
	conn.Signal(signals)

	t.register()

	lost := make(chan struct{})

	go func() {
		defer close(lost)

		for sig := range signals { // closed when the connection is
			if sig.Name != "org.freedesktop.DBus.NameOwnerChanged" || len(sig.Body) != 3 {
				continue
			}

			if name, _ := sig.Body[0].(string); name != watcherName {
				continue
			}

			if owner, _ := sig.Body[2].(string); owner != "" {
				t.register() // a new panel, or the old one restarted
			}
		}
	}()

	return t, lost, nil
}

// register tells the panel's watcher about the item. Without a watcher (no panel, or one that doesn't support the
// protocol) that's logged once, and the item waits for one to start. It runs first in newSNITray, then only on the
// goroutine that watches for the watcher.
func (t *sniTray) register() {
	ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
	defer cancel()

	err := t.conn.Object(watcherName, watcherPath).CallWithContext(ctx,
		watcherInterface+".RegisterStatusNotifierItem", 0, t.name).Err

	switch {
	case err == nil:
		t.unregistered = false
	case !t.unregistered:
		t.logger.Printf("can't show the tray icon, waiting for a panel: %v", err)
		t.unregistered = true
	}
}

func (t *sniTray) setStatus(status string) {
	if t.status == status {
		return
	}

	t.status = status
	t.props.SetMust(sniInterface, "Status", status)
	t.emit("NewStatus", status)
}

func (t *sniTray) show() { t.setStatus(statusActive) }
func (t *sniTray) hide() { t.setStatus(statusPassive) }

func (t *sniTray) setTooltip(text string) {
	t.props.SetMust(sniInterface, "ToolTip", toolTip{Icon: []pixmap{}, Title: text})
	t.emit("NewToolTip")
}

func (t *sniTray) emit(signal string, values ...any) {
	if err := t.conn.Emit(sniPath, sniInterface+"."+signal, values...); err != nil {
		t.logger.Printf("can't update the tray icon: %v", err)
	}
}

func (t *sniTray) notify(text string) {
	if err := sendNotification(t.conn, notifyTitle, text, notifyIcon); err != nil {
		t.logger.Printf("can't show a notification: %v", err)
	}
}

// sendNotification asks the desktop's notification server to show a notification.
func sendNotification(conn *dbus.Conn, summary, body, icon string) error {
	ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
	defer cancel()

	return conn.Object("org.freedesktop.Notifications", "/org/freedesktop/Notifications").CallWithContext(ctx,
		"org.freedesktop.Notifications.Notify", 0,
		"update-notifier",         // app_name
		uint32(0),                 // replaces_id: a new notification
		icon,                      // app_icon
		summary,                   // summary
		body,                      // body
		[]string{},                // actions
		map[string]dbus.Variant{}, // hints
		int32(-1),                 // expire_timeout: the server's default
	).Err
}
