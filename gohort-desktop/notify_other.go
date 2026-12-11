//go:build !darwin

package main

import "errors"

// Notifications go through the system only on macOS so far. On the other
// platforms the shim's Notification says "unsupported", as the web view's
// own absence of one did.

func notifyPermission() string { return "unsupported" }

func notifyAsk() string { return "unsupported" }

func notifySend(title, body, tag string) error {
	return errors.New("notifications are not supported on this platform")
}
