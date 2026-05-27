package main

import (
	"context"
	"os"
	"os/signal"
)

// signalNotifyContextHook is the indirection layer over signal.NotifyContext
// so tests can substitute a fake (e.g. simulate SIGINT mid-walk).
var signalNotifyContextHook = func(parent context.Context, signals ...os.Signal) (context.Context, context.CancelFunc) {
	return signal.NotifyContext(parent, signals...)
}
