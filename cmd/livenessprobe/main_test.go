/*
 Copyright (c) Huawei Technologies Co., Ltd. 2024-2024. All rights reserved.

 Licensed under the Apache License, Version 2.0 (the "License");
 you may not use this file except in compliance with the License.
 You may obtain a copy of the License at
      http://www.apache.org/licenses/LICENSE-2.0
 Unless required by applicable law or agreed to in writing, software
 distributed under the License is distributed on an "AS IS" BASIS,
 WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 See the License for the specific language governing permissions and
 limitations under the License.
*/

package main

import (
	"context"
	"flag"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"google.golang.org/grpc"
	cosispec "sigs.k8s.io/container-object-storage-interface-spec"

	"github.com/huawei/cosi-driver/pkg/utils/version"
)

// fakeIdentityServer impersonates a healthy COSI driver identity service.
type fakeIdentityServer struct {
	cosispec.UnimplementedIdentityServer
}

// DriverGetInfo answers a minimal successful response.
func (f *fakeIdentityServer) DriverGetInfo(context.Context, *cosispec.DriverGetInfoRequest) (*cosispec.DriverGetInfoResponse, error) {
	return &cosispec.DriverGetInfoResponse{}, nil
}

// runMain runs main() for real with flag overrides and version registration
// stubbed (it needs a live K8s API), returning a channel closed on return.
func runMain(t *testing.T, flagOverrides map[string]string) chan struct{} {
	t.Helper()

	patches := gomonkey.ApplyFunc(version.RegisterVersion,
		func(_, _, _ string) error { return nil })
	t.Cleanup(patches.Reset)

	savedArgs := os.Args
	os.Args = []string{"livenessprobe"}
	t.Cleanup(func() { os.Args = savedArgs })

	for name, value := range flagOverrides {
		if err := flag.Set(name, value); err != nil {
			t.Fatalf("failed to set flag [%s]=[%s]: %v", name, value, err)
		}
	}

	done := make(chan struct{})
	go func() {
		main()
		close(done)
	}()
	return done
}

// waitMainReturned fails the test if main() does not return in time.
func waitMainReturned(t *testing.T, done chan struct{}, timeout time.Duration, context string) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(timeout):
		t.Fatalf("main() did not return within %v: %s", timeout, context)
	}
}

// TestMain_ProbeListenFailed_Exits verifies the probe exits via SIGINT when
// the http endpoint is unlistenable, instead of silently staying alive.
func TestMain_ProbeListenFailed_Exits(t *testing.T) {
	// occupy a tcp port so ListenAndServe on it is guaranteed to fail
	blocker, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to occupy a port for the test: %v", err)
	}
	defer blocker.Close()

	done := runMain(t, map[string]string{
		"http-endpoint": blocker.Addr().String(),
	})

	waitMainReturned(t, done, 10*time.Second,
		"the probe should exit after the http server failed to listen")
}

// TestMain_ServesHealthz verifies /healthz answers 200 end to end while a
// healthy COSI driver is reachable; main keeps running until the test
// process exits, because a returned main() closes signalChan without
// signal.Stop and a later real signal would panic on the closed channel.
func TestMain_ServesHealthz(t *testing.T) {
	// start a fake cosi driver identity service on a unix socket
	sockPath := filepath.Join(t.TempDir(), "cosi.sock")
	driverListener, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("failed to listen on unix socket [%s]: %v", sockPath, err)
	}
	defer driverListener.Close()

	driverServer := grpc.NewServer()
	cosispec.RegisterIdentityServer(driverServer, &fakeIdentityServer{})
	go func() {
		_ = driverServer.Serve(driverListener)
	}()
	defer driverServer.Stop()

	// pick a free tcp port for the probe http endpoint
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to pick a free port for the test: %v", err)
	}
	addr := probe.Addr().String()
	_ = probe.Close()

	_ = runMain(t, map[string]string{
		"driver-address": sockPath,
		"http-endpoint":  addr,
	})

	// /healthz must answer 200 while the fake driver is healthy
	endpoint := "http://" + addr + "/healthz"
	client := &http.Client{Timeout: 10 * time.Second}
	deadline := time.Now().Add(5 * time.Second)
	for {
		resp, err := client.Get(endpoint)
		if err == nil {
			if resp.StatusCode != http.StatusOK {
				t.Errorf("expect status 200 when the cosi driver is healthy, got [%d]", resp.StatusCode)
			}
			_ = resp.Body.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("probe server did not become reachable on [%s]: %v", endpoint, err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}
