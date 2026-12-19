package main

import (
	"os"
	"sync"
	"testing"
)

// Tests never show real desktop notifications; they record them instead.
var notified = struct {
	sync.Mutex
	titles []string
}{}

func TestMain(m *testing.M) {
	notifyFunc = func(title, body, icon string, actions []notifyAction) {
		notified.Lock()
		notified.titles = append(notified.titles, title)
		notified.Unlock()
	}
	os.Exit(m.Run())
}
