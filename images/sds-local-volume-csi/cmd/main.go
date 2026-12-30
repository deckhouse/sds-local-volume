/*
Copyright 2025 Flant JSC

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
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"

	"github.com/go-logr/logr"
	v1 "k8s.io/api/core/v1"
	sv1 "k8s.io/api/storage/v1"
	extv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/deckhouse/sds-common-lib/logger"
	"github.com/deckhouse/sds-common-lib/monitoring"
	"github.com/deckhouse/sds-common-lib/monitoring/csimetrics"
	slv "github.com/deckhouse/sds-local-volume/api/v1alpha1"
	"github.com/deckhouse/sds-local-volume/images/sds-local-volume-csi/config"
	"github.com/deckhouse/sds-local-volume/images/sds-local-volume-csi/driver"
	"github.com/deckhouse/sds-local-volume/images/sds-local-volume-csi/pkg/kubutils"
	"github.com/deckhouse/sds-local-volume/images/sds-local-volume-csi/pkg/metricsauth"
	"github.com/deckhouse/sds-local-volume/images/sds-local-volume-csi/pkg/trim"
	snc "github.com/deckhouse/sds-node-configurator/api/v1alpha1"
)

var (
	resourcesSchemeFuncs = []func(*apiruntime.Scheme) error{
		snc.AddToScheme,
		slv.AddToScheme,
		clientgoscheme.AddToScheme,
		extv1.AddToScheme,
		v1.AddToScheme,
		sv1.AddToScheme,
	}
)

// healthHandler answers the kubelet probes. A failed write only means the prober
// went away before reading the answer, so it is logged rather than taken as a
// reason to stop the driver.
func healthHandler(log logger.Logger) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		if _, err := fmt.Fprint(w, "OK"); err != nil {
			log.Error("unable to write the health check response", logger.Err(err))
		}
	}
}

func main() {
	ctx, cancel := context.WithCancel(context.Background())

	cfgParams, err := config.NewConfig()
	if err != nil {
		fmt.Fprintf(os.Stderr, "unable to create NewConfig, err: %s\n", err.Error())
		os.Exit(1)
	}

	log, err := logger.NewLogger(cfgParams.Loglevel)
	if err != nil {
		fmt.Printf("unable to create NewLogger, err: %v\n", err)
		os.Exit(1)
	}

	// The controller-runtime client logs API warnings through its global logger;
	// without this they are dropped.
	ctrllog.SetLogger(log.GetLogger())

	log.Info("starting sds-local-volume-csi", "version", cfgParams.Version)

	kConfig, err := kubutils.KubernetesDefaultConfigCreate()
	if err != nil {
		log.Error("unable to KubernetesDefaultConfigCreate", logger.Err(err))
		os.Exit(1)
	}
	log.Info("kubernetes config has been successfully created.")

	scheme := apiruntime.NewScheme()
	for _, f := range resourcesSchemeFuncs {
		err := f(scheme)
		if err != nil {
			log.Error("unable to add scheme to func", logger.Err(err))
			os.Exit(1)
		}
	}
	log.Info("successfully read scheme CR")

	cl, err := client.New(kConfig, client.Options{
		Scheme: scheme,
	})

	http.HandleFunc("/healthz", healthHandler(log))
	http.HandleFunc("/readyz", healthHandler(log))
	go func() {
		err = http.ListenAndServe(cfgParams.HealthProbeBindAddress, nil)
		if err != nil {
			log.Error("create probes", logger.Err(err))
		}
	}()

	// The driver runs no controller-runtime manager, so it keeps its own registry
	// and serves it on a dedicated listener. A separate mux keeps /metrics off the
	// default one used by the health probes above.
	metricStorage := monitoring.NewStorage()
	csiMetrics, err := csimetrics.New(metricStorage, "sds_local_volume_csi")
	if err != nil {
		log.Error("unable to register the metrics", logger.Err(err))
		os.Exit(1)
	}
	metricsTarget, err := metricsauth.TargetFromEnv()
	if err != nil {
		log.Error("unable to read the metrics authorization settings", logger.Err(err))
		os.Exit(1)
	}
	if metricsTarget.Enabled() {
		clientset, err := kubernetes.NewForConfig(kConfig)
		if err != nil {
			log.Error("unable to create the client of the metrics authorization", logger.Err(err))
			os.Exit(1)
		}
		metricsServer, err := metricsauth.NewServer(cfgParams.MetricsBindAddress, clientset, metricsTarget,
			metricStorage.Handler(), slog.New(logr.ToSlogHandler(log.GetLogger())))
		if err != nil {
			log.Error("unable to set up the metrics server", logger.Err(err))
			os.Exit(1)
		}
		go func() {
			if err := metricsServer.Start(ctx); err != nil {
				log.Error("unable to serve the metrics", logger.Err(err))
			}
		}()
	} else {
		metricsServer := monitoring.NewServer(cfgParams.MetricsBindAddress, metricStorage, log)
		go func() {
			if err := metricsServer.Start(ctx); err != nil {
				log.Error("unable to serve the metrics", logger.Err(err))
			}
		}()
	}
	log.Info("metrics registered", "address", cfgParams.MetricsBindAddress+monitoring.MetricsPath, "authorized", metricsTarget.Enabled())

	drv, err := driver.NewDriver(cfgParams.CsiAddress, cfgParams.DriverName, cfgParams.Address, &cfgParams.NodeName, log, csiMetrics, cl)
	if err != nil {
		log.Error("create NewDriver", logger.Err(err))
	}

	var trimmer *trim.Trimmer
	if cfgParams.ThinVolumeTrimInterval > 0 {
		trimmer, err = trim.New(log, metricStorage, cfgParams.DriverName, cfgParams.NodeName, cfgParams.ThinVolumeTrimInterval)
		if err != nil {
			log.Error("unable to set up the trim of thin volumes", logger.Err(err))
			os.Exit(1)
		}
		drv.SetTrimmer(trimmer)
	}

	defer cancel()

	c := make(chan os.Signal, 1)
	signal.Notify(c, os.Interrupt, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-c
		cancel()
	}()

	if trimmer != nil {
		go trimmer.Run(ctx)
	}

	if err := drv.Run(ctx); err != nil {
		log.Error("[dev.Run]", logger.Err(err))
	}
}
