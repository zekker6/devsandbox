package main

import (
	"context"
	"syscall"
	"testing"
	"time"

	"devsandbox/internal/proxy"
)

func TestStartProxyServer_SignalCancelsTheLaunch(t *testing.T) {
	pCfg := proxy.NewConfig(t.TempDir(), 0)
	pCfg.MITM = false
	pCfg.BindAddress = "127.0.0.1"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	res, err := startProxyServer(pCfg, cancel)
	if err != nil {
		t.Fatal(err)
	}
	defer res.cleanup()

	if err := syscall.Kill(syscall.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ctx.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the launch context survived the signal that stopped the proxy")
	}
	if !res.signaled.Load() {
		t.Error("signaled is not set")
	}
}
