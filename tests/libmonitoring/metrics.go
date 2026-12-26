package libmonitoring

import (
	"kubevirt.io/kubevirt/pkg/monitoring/metrics/common/workqueue"
	virtapi "kubevirt.io/kubevirt/pkg/monitoring/metrics/virt-api"
	virtcontroller "kubevirt.io/kubevirt/pkg/monitoring/metrics/virt-controller"
	virtexportproxy "kubevirt.io/kubevirt/pkg/monitoring/metrics/virt-exportproxy"
	virthandler "kubevirt.io/kubevirt/pkg/monitoring/metrics/virt-handler"
	virtoperator "kubevirt.io/kubevirt/pkg/monitoring/metrics/virt-operator"
	synccontrollermetrics "kubevirt.io/kubevirt/pkg/monitoring/metrics/virt-synchronization-controller"
	"kubevirt.io/kubevirt/pkg/monitoring/rules"
)

func RegisterAllMetrics() error {
	if err := virtcontroller.SetupMetrics(nil, nil, nil, nil); err != nil {
		return err
	}

	if err := virtcontroller.RegisterLeaderMetrics(); err != nil {
		return err
	}

	if err := virtapi.SetupMetrics(); err != nil {
		return err
	}

	if err := virtoperator.SetupMetrics(); err != nil {
		return err
	}

	if err := virtoperator.RegisterLeaderMetrics(); err != nil {
		return err
	}

	// maxRequestsInFlight must be >= 1; doc/metrics registration does not scrape.
	if err := virthandler.SetupMetrics("", 1, nil, nil, nil, nil); err != nil {
		return err
	}

	if err := synccontrollermetrics.SetupMetrics(); err != nil {
		return err
	}

	if err := virtexportproxy.SetupMetrics(); err != nil {
		return err
	}

	if err := rules.SetupRules(""); err != nil {
		return err
	}

	// Create dummy workqueue metrics
	workqueueMetricsProvider := workqueue.NewPrometheusMetricsProvider()
	workqueueMetricsProvider.NewAddsMetric("")
	workqueueMetricsProvider.NewDepthMetric("")
	workqueueMetricsProvider.NewLatencyMetric("")
	workqueueMetricsProvider.NewWorkDurationMetric("")
	workqueueMetricsProvider.NewUnfinishedWorkSecondsMetric("")
	workqueueMetricsProvider.NewLongestRunningProcessorSecondsMetric("")
	workqueueMetricsProvider.NewRetriesMetric("")

	return nil
}
