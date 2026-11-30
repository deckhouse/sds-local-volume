/*
Copyright 2026 Flant JSC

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

package metricsauth

import (
	"context"
	"crypto/tls"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

const (
	prometheusToken = "prometheus-token"
	otherToken      = "other-token"
	prometheusUser  = "system:serviceaccount:d8-monitoring:prometheus"
)

type fakeAPI struct {
	mu    sync.Mutex
	specs []authorizationv1.SubjectAccessReviewSpec
}

func (f *fakeAPI) client() *fake.Clientset {
	c := fake.NewClientset()
	c.PrependReactor("create", "tokenreviews", func(a k8stesting.Action) (bool, runtime.Object, error) {
		tr := a.(k8stesting.CreateAction).GetObject().(*authenticationv1.TokenReview).DeepCopy()
		switch tr.Spec.Token {
		case prometheusToken:
			tr.Status.Authenticated = true
			tr.Status.User = authenticationv1.UserInfo{Username: prometheusUser}
		case otherToken:
			tr.Status.Authenticated = true
			tr.Status.User = authenticationv1.UserInfo{Username: "system:serviceaccount:default:default"}
		}
		return true, tr, nil
	})
	c.PrependReactor("create", "subjectaccessreviews", func(a k8stesting.Action) (bool, runtime.Object, error) {
		sar := a.(k8stesting.CreateAction).GetObject().(*authorizationv1.SubjectAccessReview).DeepCopy()
		f.mu.Lock()
		f.specs = append(f.specs, sar.Spec)
		f.mu.Unlock()
		sar.Status.Allowed = sar.Spec.User == prometheusUser
		return true, sar, nil
	})
	return c
}

func (f *fakeAPI) lastSpec(t *testing.T) authorizationv1.SubjectAccessReviewSpec {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.specs) == 0 {
		t.Fatal("no SubjectAccessReview was made")
	}
	return f.specs[len(f.specs)-1]
}

func metricsHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "metric 1\n")
	})
}

func get(t *testing.T, c *http.Client, url, token string) int {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode
}

func TestHandlerAuthorizesScrapesForTheTarget(t *testing.T) {
	for _, target := range []Target{
		{Namespace: "d8-sds-local-volume", Resource: "deployments", Name: "csi-controller"},
		{Namespace: "d8-sds-local-volume", Resource: "daemonsets", Name: "csi-node"},
	} {
		t.Run(target.Resource, func(t *testing.T) {
			api := &fakeAPI{}
			h, err := Handler(api.client(), target, metricsHandler(), slog.New(slog.DiscardHandler))
			if err != nil {
				t.Fatal(err)
			}
			srv := httptest.NewServer(h)
			defer srv.Close()

			if code := get(t, srv.Client(), srv.URL+MetricsPath, ""); code != http.StatusUnauthorized {
				t.Errorf("without a token: %d, want 401", code)
			}
			if code := get(t, srv.Client(), srv.URL+MetricsPath, "garbage"); code != http.StatusUnauthorized {
				t.Errorf("with an invalid token: %d, want 401", code)
			}
			if code := get(t, srv.Client(), srv.URL+MetricsPath, otherToken); code != http.StatusForbidden {
				t.Errorf("with a token without the right: %d, want 403", code)
			}
			if code := get(t, srv.Client(), srv.URL+MetricsPath, prometheusToken); code != http.StatusOK {
				t.Errorf("with the Prometheus token: %d, want 200", code)
			}
			if code := get(t, srv.Client(), srv.URL+"/healthz", prometheusToken); code != http.StatusNotFound {
				t.Errorf("a path other than %s: %d, want 404", MetricsPath, code)
			}

			attrs := api.lastSpec(t).ResourceAttributes
			want := authorizationv1.ResourceAttributes{
				Namespace:   target.Namespace,
				Verb:        "get",
				Group:       "apps",
				Version:     "v1",
				Resource:    target.Resource,
				Subresource: "prometheus-metrics",
				Name:        target.Name,
			}
			if attrs == nil || *attrs != want {
				t.Errorf("SubjectAccessReview resourceAttributes = %+v, want %+v", attrs, want)
			}
		})
	}
}

func TestServerServesHTTPSWithASelfSignedCertificate(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}

	api := &fakeAPI{}
	target := Target{Namespace: "d8-sds-local-volume", Resource: "daemonsets", Name: "csi-node"}
	srv, err := NewServer(addr, api.client(), target, metricsHandler(), slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Start(ctx) }()

	c := &http.Client{
		Timeout:   5 * time.Second,
		Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}, //nolint:gosec // the server certificate is self-signed, as Prometheus scrapes it
	}
	url := "https://" + addr + MetricsPath
	deadline := time.Now().Add(5 * time.Second)
	for {
		conn, err := tls.Dial("tcp", addr, &tls.Config{InsecureSkipVerify: true}) //nolint:gosec // see above
		if err == nil {
			_ = conn.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the server did not start: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}

	if code := get(t, c, url, ""); code != http.StatusUnauthorized {
		t.Errorf("without a token: %d, want 401", code)
	}
	if code := get(t, c, url, otherToken); code != http.StatusForbidden {
		t.Errorf("with a token without the right: %d, want 403", code)
	}
	if code := get(t, c, url, prometheusToken); code != http.StatusOK {
		t.Errorf("with the Prometheus token: %d, want 200", code)
	}

	cancel()
	if err := <-done; err != nil {
		t.Errorf("Start returned %v after the context was cancelled", err)
	}
}

func TestTargetFromEnv(t *testing.T) {
	cases := []struct {
		name                      string
		namespace, deployment, ds string
		want                      Target
		wantErr                   bool
	}{
		{name: "unset"},
		{name: "deployment", namespace: "ns", deployment: "csi-controller", want: Target{Namespace: "ns", Resource: "deployments", Name: "csi-controller"}},
		{name: "daemonset", namespace: "ns", ds: "csi-node", want: Target{Namespace: "ns", Resource: "daemonsets", Name: "csi-node"}},
		{name: "both", namespace: "ns", deployment: "a", ds: "b", wantErr: true},
		{name: "no namespace", deployment: "a", wantErr: true},
		{name: "namespace only", namespace: "ns", wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(NamespaceEnvName, tc.namespace)
			t.Setenv(DeploymentEnvName, tc.deployment)
			t.Setenv(DaemonSetEnvName, tc.ds)
			got, err := TargetFromEnv()
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
			if got != tc.want {
				t.Errorf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}
