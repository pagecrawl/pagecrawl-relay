module github.com/pagecrawl/pagecrawl-relay

go 1.22

// A minimum, not a pin: a newer local Go still builds it. Release builds use this version,
// which carries standard library security fixes.
toolchain go1.27.5

require github.com/gorilla/websocket v1.5.3

require (
	fyne.io/systray v1.12.2 // indirect
	github.com/godbus/dbus/v5 v5.1.0 // indirect
	golang.org/x/sys v0.15.0 // indirect
)
