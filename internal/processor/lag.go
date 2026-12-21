package processor

import (
	"context"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/twmb/franz-go/pkg/kadm"
)

var lagDesc = prometheus.NewDesc("processor_lag_messages",
	"Messages in the topic the group has not committed yet. The same on every replica.", nil, nil)

// lagCollector asks Kafka at scrape time: a consumer that is stuck could not
// report its own lag.
type lagCollector struct {
	kafka *kadm.Client
	group string
}

func (lagCollector) Describe(ch chan<- *prometheus.Desc) { ch <- lagDesc }

func (c lagCollector) Collect(ch chan<- prometheus.Metric) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	lags, err := c.kafka.Lag(ctx, c.group)
	if err == nil {
		err = lags.Error()
	}
	if err != nil {
		ch <- prometheus.NewInvalidMetric(lagDesc, err)
		return
	}
	ch <- prometheus.MustNewConstMetric(lagDesc, prometheus.GaugeValue, float64(lags[c.group].Lag.Total()))
}
