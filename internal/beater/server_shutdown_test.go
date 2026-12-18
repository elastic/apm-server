// Licensed to Elasticsearch B.V. under one or more contributor
// license agreements. See the NOTICE file distributed with
// this work for additional information regarding copyright
// ownership. Elasticsearch B.V. licenses this file to you under
// the Apache License, Version 2.0 (the "License"); you may
// not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing,
// software distributed under the License is distributed on an
// "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
// KIND, either express or implied.  See the License for the
// specific language governing permissions and limitations
// under the License.

package beater

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/elastic/beats/v7/pkg/logp/logptest"

	"github.com/elastic/apm-server/internal/beater/config"
)

// TestServerRunBoundsGRPCGracefulStop checks that an in-flight gRPC RPC
// that never finishes on its own does not keep run from returning once
// shutdown_timeout has elapsed, and that an in-flight HTTP request still
// gets the full shutdown_timeout to complete while gRPC is being forced.
func TestServerRunBoundsGRPCGracefulStop(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.ShutdownTimeout = time.Second
	logger := logptest.NewTestingLogger(t, "")

	var httpStartOnce sync.Once
	httpStarted := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("/slow", func(w http.ResponseWriter, _ *http.Request) {
		httpStartOnce.Do(func() { close(httpStarted) })
		// Well within shutdown_timeout, but longer than the gRPC stop path
		// would leave it if HTTP shared a deadline that gRPC had used up.
		time.Sleep(300 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	})

	var startOnce sync.Once
	started := make(chan struct{})
	handler := func(_ any, ctx context.Context, dec func(any) error, _ grpc.UnaryServerInterceptor) (any, error) {
		if err := dec(new(emptypb.Empty)); err != nil {
			return nil, err
		}
		startOnce.Do(func() { close(started) })
		// Only returns once the server cancels the RPC context via Stop.
		<-ctx.Done()
		return nil, ctx.Err()
	}

	grpcServer := grpc.NewServer()
	grpcServer.RegisterService(&grpc.ServiceDesc{
		ServiceName: "apmservertest.Blocking",
		HandlerType: (*any)(nil),
		Methods:     []grpc.MethodDesc{{MethodName: "Block", Handler: handler}},
	}, nil)

	grpcListener, err := net.Listen("tcp", "localhost:0")
	require.NoError(t, err)
	httpListener, err := net.Listen("tcp", "localhost:0")
	require.NoError(t, err)
	srv := server{
		logger: logger,
		cfg:    cfg,
		httpServer: &httpServer{
			Server:       &http.Server{Handler: mux},
			cfg:          cfg,
			logger:       logger,
			grpcListener: grpcListener,
			httpListener: httpListener,
		},
		grpcServer: grpcServer,
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runErr := make(chan error, 1)
	go func() { runErr <- srv.run(ctx) }()

	conn, err := grpc.NewClient(grpcListener.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	defer conn.Close()
	go func() {
		_ = conn.Invoke(context.Background(), "/apmservertest.Blocking/Block", &emptypb.Empty{}, &emptypb.Empty{})
	}()
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("RPC did not start")
	}

	httpResult := make(chan error, 1)
	go func() {
		resp, err := http.Get("http://" + httpListener.Addr().String() + "/slow")
		if err == nil {
			err = resp.Body.Close()
			if err == nil && resp.StatusCode != http.StatusOK {
				err = fmt.Errorf("unexpected status %d", resp.StatusCode)
			}
		}
		httpResult <- err
	}()
	select {
	case <-httpStarted:
	case <-time.After(10 * time.Second):
		t.Fatal("HTTP request did not start")
	}

	cancel()
	select {
	case err := <-runErr:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("server.run did not return within shutdown_timeout while an RPC was in flight")
	}
	select {
	case err := <-httpResult:
		require.NoError(t, err, "in-flight HTTP request was cut off during shutdown")
	case <-time.After(10 * time.Second):
		t.Fatal("HTTP request did not complete")
	}
}
