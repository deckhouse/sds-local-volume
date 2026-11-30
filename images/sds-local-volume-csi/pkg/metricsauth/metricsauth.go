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
	"fmt"
	"log/slog"
	"net/http"
	"os"

	kuberbacauth "github.com/deckhouse/deckhouse/pkg/kube-rbac-auth"
)

const (
	NamespaceEnvName  = "METRICS_AUTHORIZATION_NAMESPACE"
	DeploymentEnvName = "METRICS_AUTHORIZATION_DEPLOYMENT"
	DaemonSetEnvName  = "METRICS_AUTHORIZATION_DAEMONSET"

	MetricsPath = "/metrics"
)

type Target struct {
	Namespace string
	Resource  string
	Name      string
}

func (t Target) Enabled() bool {
	return t.Namespace != "" && t.Resource != "" && t.Name != ""
}

func TargetFromEnv() (Target, error) {
	namespace := os.Getenv(NamespaceEnvName)
	deployment := os.Getenv(DeploymentEnvName)
	daemonSet := os.Getenv(DaemonSetEnvName)

	switch {
	case namespace == "" && deployment == "" && daemonSet == "":
		return Target{}, nil
	case deployment != "" && daemonSet != "":
		return Target{}, fmt.Errorf("%s and %s are mutually exclusive", DeploymentEnvName, DaemonSetEnvName)
	case namespace == "":
		return Target{}, fmt.Errorf("%s is required with %s or %s", NamespaceEnvName, DeploymentEnvName, DaemonSetEnvName)
	case deployment != "":
		return Target{Namespace: namespace, Resource: "deployments", Name: deployment}, nil
	case daemonSet != "":
		return Target{Namespace: namespace, Resource: "daemonsets", Name: daemonSet}, nil
	default:
		return Target{}, fmt.Errorf("%s requires %s or %s", NamespaceEnvName, DeploymentEnvName, DaemonSetEnvName)
	}
}

func (t Target) config(log *slog.Logger) kuberbacauth.Config {
	return kuberbacauth.Config{
		Rules: []kuberbacauth.Rule{{
			Path: MetricsPath,
			ResourceAttributes: kuberbacauth.ResourceAttributes{
				Namespace:   t.Namespace,
				APIGroup:    "apps",
				APIVersion:  "v1",
				Resource:    t.Resource,
				Subresource: "prometheus-metrics",
				Name:        t.Name,
			},
		}},
		Logger: log,
	}
}

func Handler(client kuberbacauth.Client, target Target, metrics http.Handler, log *slog.Logger) (http.Handler, error) {
	if !target.Enabled() {
		return nil, fmt.Errorf("the metrics authorization target is not set")
	}
	middleware, err := kuberbacauth.New(client, target.config(log))
	if err != nil {
		return nil, fmt.Errorf("create the metrics authorization: %w", err)
	}
	mux := http.NewServeMux()
	mux.Handle(MetricsPath, metrics)
	return middleware.Handler(mux), nil
}

type Server struct {
	addr    string
	handler http.Handler
	log     *slog.Logger
}

func NewServer(addr string, client kuberbacauth.Client, target Target, metrics http.Handler, log *slog.Logger) (*Server, error) {
	h, err := Handler(client, target, metrics, log)
	if err != nil {
		return nil, err
	}
	return &Server{addr: addr, handler: h, log: log}, nil
}

func (s *Server) Start(ctx context.Context) error {
	s.log.Info("serving authorized metrics over HTTPS", "address", s.addr+MetricsPath)
	return kuberbacauth.ListenAndServeTLS(ctx, kuberbacauth.ServerConfig{Address: s.addr, Handler: s.handler, Logger: s.log})
}
