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
	"io/fs"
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

// imageData is the (iiibiiay) image of a notification: rows of RGBA, not premultiplied.
type imageData struct {
	Width, Height, RowStride int32
	HasAlpha                 bool
	BitsPerSample, Channels  int32
	Data                     []byte
}

// loadIcon reads an icon from PNG files, one for each size.
func loadIcon(fsys fs.FS, files ...string) ([]*image.NRGBA, error) {
	icon := make([]*image.NRGBA, 0, len(files))

	for _, file := range files {
		f, err := fsys.Open(file)
		if err != nil {
			return nil, err
		}

		img, err := png.Decode(f)
		_ = f.Close()

		if err != nil {
			return nil, fmt.Errorf("%s: %w", file, err)
		}

		icon = append(icon, toNRGBA(img))
	}

	return icon, nil
}

// toNRGBA converts an image to straight (not premultiplied) RGBA, without gaps between the rows.
func toNRGBA(img image.Image) *image.NRGBA {
	b := img.Bounds()
	nrgba := image.NewNRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	draw.Draw(nrgba, nrgba.Bounds(), img, b.Min, draw.Src)

	return nrgba
}

// toPixmap converts an image from toNRGBA to the tray's form.
func toPixmap(img *image.NRGBA) pixmap {
	data := make([]byte, 0, len(img.Pix))
	for i := 0; i < len(img.Pix); i += 4 {
		p := img.Pix[i : i+4 : i+4]
		data = append(data, p[3], p[0], p[1], p[2])
	}

	return pixmap{
		Width:  int32(img.Rect.Dx()), //nolint:gosec // G115: icon sizes fit in int32
		Height: int32(img.Rect.Dy()), //nolint:gosec // G115: icon sizes fit in int32
		Data:   data,
	}
}

// toImageData converts an image from toNRGBA to the notification's form.
func toImageData(img *image.NRGBA) imageData {
	return imageData{
		Width:         int32(img.Rect.Dx()), //nolint:gosec // G115: icon sizes fit in int32
		Height:        int32(img.Rect.Dy()), //nolint:gosec // G115: icon sizes fit in int32
		RowStride:     int32(img.Stride),    //nolint:gosec // G115: icon sizes fit in int32
		HasAlpha:      true,
		BitsPerSample: 8,
		Channels:      4,
		Data:          img.Pix,
	}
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
	name   string    // our bus name, as registered with the watcher
	image  imageData // the notifications' icon
	props  *prop.Properties
	logger *log.Logger
	status string // as last set

	unregistered bool // registering failed, and that has been logged; only register touches it
}

// newSNITray puts an item on conn, hidden, and registers it with the panel, now and whenever the panel's watcher
// starts again. The icon has one image or more, the largest last. The returned channel is closed when the connection is
// lost.
func newSNITray(conn *dbus.Conn, icon []*image.NRGBA, logger *log.Logger) (*sniTray, <-chan struct{}, error) {
	t := &sniTray{
		conn:   conn,
		name:   fmt.Sprintf("org.kde.StatusNotifierItem-%d-1", os.Getpid()),
		image:  toImageData(icon[len(icon)-1]),
		logger: logger,
		status: statusPassive,
	}

	pixmaps := make([]pixmap, 0, len(icon))
	for _, img := range icon {
		pixmaps = append(pixmaps, toPixmap(img))
	}

	constant := func(v any) *prop.Prop { return &prop.Prop{Value: v, Emit: prop.EmitFalse} }

	props, err := prop.Export(conn, sniPath, prop.Map{sniInterface: {
		"Category":   constant("SystemServices"),
		"Id":         constant("update-notifier"),
		"Title":      constant("update-notifier"),
		"Status":     constant(statusPassive),
		"WindowId":   constant(int32(0)),
		"IconName":   constant(""),
		"IconPixmap": constant(pixmaps),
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
	if err := sendNotification(t.conn, notifyTitle, text, t.image); err != nil {
		t.logger.Printf("can't show a notification: %v", err)
	}
}

// sendNotification asks the desktop's notification server to show a notification.
func sendNotification(conn *dbus.Conn, summary, body string, icon imageData) error {
	ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
	defer cancel()

	hints := map[string]dbus.Variant{"image-data": dbus.MakeVariant(icon)}

	return conn.Object("org.freedesktop.Notifications", "/org/freedesktop/Notifications").CallWithContext(ctx,
		"org.freedesktop.Notifications.Notify", 0,
		"update-notifier", // app_name
		uint32(0),         // replaces_id: a new notification
		"",                // app_icon: none, the image is in the hints
		summary,           // summary
		body,              // body
		[]string{},        // actions
		hints,             // hints
		int32(-1),         // expire_timeout: the server's default
	).Err
}
