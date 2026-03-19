package main

import (
	"flag"
	"fmt"
	"github.com/Digital-Shane/macos-process-exporter/process"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/prometheus/common/expfmt"
	"io"
	"log"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var (
	listenAddress      string
	collectionInterval time.Duration
	minimumCPUPercent  float64
	minimumMemoryMB    float64
	logLevel           string
	once               bool

	includeNames        []string
	excludeNames        []string
	includePIDs         []int32
	includeCmdlineRegex []string

	// Create the metrics that will be updated in the script
	metricCPUPercent = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "macos_process_cpu_percent",
			Help: "CPU usage percentage over the most recent collection interval. Values may exceed 100 on multicore systems.",
		},
		[]string{"pid", "process_name"},
	)

	metricResidentMemory = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "macos_process_resident_memory_bytes",
			Help: "Resident set size in bytes.",
		},
		[]string{"pid", "process_name"},
	)

	metricVirtualMemory = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "macos_process_virtual_memory_bytes",
			Help: "Virtual memory size in bytes.",
		},
		[]string{"pid", "process_name"},
	)

	metricCollectorDuration = prometheus.NewGauge(
		prometheus.GaugeOpts{
			Name: "macos_process_collector_duration_seconds",
			Help: "Duration of the most recent collection pass.",
		},
	)

	metricCollectorSuccess = prometheus.NewGauge(
		prometheus.GaugeOpts{
			Name: "macos_process_collector_success",
			Help: "1 if the last full collection pass completed successfully, else 0.",
		},
	)

	metricProcessesObserved = prometheus.NewGauge(
		prometheus.GaugeOpts{
			Name: "macos_processes_observed",
			Help: "Number of processes seen during the most recent collection pass.",
		},
	)
)

func init() {
	flag.StringVar(&listenAddress, "listen-address", "127.0.0.1:9105", "HTTP listen address")
	flag.DurationVar(&collectionInterval, "collection-interval", 15*time.Second, "Background collection interval")
	flag.Float64Var(&minimumCPUPercent, "min-cpu-percent", 0, "Only include processes whose CPU percent meets this minimum")
	flag.Float64Var(&minimumMemoryMB, "min-memory-mb", 0, "Only include processes whose resident memory meets this minimum in MB")
	flag.StringVar(&logLevel, "log-level", "info", "Log level: debug, info, warn, error")
	flag.BoolVar(&once, "once", false, "Collect once, print metrics, and exit")
	flag.Func("include-name", "Repeatable or comma-separated process-name allowlist", appendCSV(&includeNames))
	flag.Func("exclude-name", "Repeatable or comma-separated process-name denylist", appendCSV(&excludeNames))
	flag.Func("include-pid", "Repeatable or comma-separated PID allowlist", appendCSVInt32(&includePIDs))
	flag.Func("include-cmdline-regex", "Repeatable or comma-separated command-line regex allowlist", appendCSV(&includeCmdlineRegex))

	// Disable default go collectors. This metric collector has a tiny resource footprint
	// that does not require advanced monitoring directly. Removing these collectors will reduce
	// the speed that Prometheus data directory grows without requiring users to filter out
	// base metrics.
	prometheus.Unregister(collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	prometheus.Unregister(collectors.NewGoCollector())

	// Add the metrics we are going to gather from process inspection
	prometheus.MustRegister(metricCPUPercent)
	prometheus.MustRegister(metricResidentMemory)
	prometheus.MustRegister(metricVirtualMemory)
	prometheus.MustRegister(metricCollectorDuration)
	prometheus.MustRegister(metricCollectorSuccess)
	prometheus.MustRegister(metricProcessesObserved)
}

func main() {
	flag.Parse()

	if collectionInterval <= 0 {
		log.Fatalln("Collection interval must be greater than zero.")
	}

	compiledCmdlineRegex, err := compileRegexFlags(includeCmdlineRegex)
	if err != nil {
		log.Fatalln(err)
	}

	scanner, err := process.NewScanner(
		logLevel,
		includeNames,
		excludeNames,
		includePIDs,
		compiledCmdlineRegex,
		minimumCPUPercent,
		minimumMemoryMB,
	)
	if err != nil {
		log.Fatalln(err)
	}

	if once {
		updateMetrics(scanner)
		if err := writeMetrics(os.Stdout); err != nil {
			log.Fatal(err)
		}
		return
	}

	// Gather one collection cycle before the first scrape arrives.
	updateMetrics(scanner)

	// Create a ticker to gather metrics every interval
	ticker := time.NewTicker(collectionInterval)
	defer ticker.Stop()

	// Start a go routine for updating metrics
	go func() {
		for range ticker.C {
			updateMetrics(scanner)
			ticker.Reset(collectionInterval)
		}
	}()

	// Create server to handle metrics endpoint
	http.Handle("/metrics", promhttp.Handler())
	server := &http.Server{
		Addr:         listenAddress,
		ReadTimeout:  15 * time.Second,
		WriteTimeout: 15 * time.Second,
	}
	log.Printf("Starting server on %s", listenAddress)
	log.Fatal(server.ListenAndServe())
}

func updateMetrics(scanner *process.Scanner) {
	collection, err := scanner.Update()
	metricCollectorDuration.Set(collection.Duration.Seconds())
	metricProcessesObserved.Set(float64(collection.ProcessesObserved))

	if err != nil {
		metricCollectorSuccess.Set(0)
		log.Printf("Failed to gather process metrics: %v", err)
		return
	}

	metricCollectorSuccess.Set(1)

	// CPU Percent
	updateGaugeVec(metricCPUPercent, collection.CPUPercent)

	// Resident Memory
	updateGaugeVec(metricResidentMemory, collection.ResidentMemory)

	// Virtual Memory
	updateGaugeVec(metricVirtualMemory, collection.VirtualMemory)
}

func updateGaugeVec(gauge *prometheus.GaugeVec, samples []process.ProcessMetric) {
	gauge.Reset()
	for i := range samples {
		gauge.With(prometheus.Labels{
			"pid":          samples[i].PID,
			"process_name": samples[i].ProcessName,
		}).Set(samples[i].Value)
	}
}

func writeMetrics(writer io.Writer) error {
	metricFamilies, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		return err
	}

	encoder := expfmt.NewEncoder(writer, expfmt.FmtText)
	for i := range metricFamilies {
		if err := encoder.Encode(metricFamilies[i]); err != nil {
			return err
		}
	}

	return nil
}

func compileRegexFlags(values []string) ([]*regexp.Regexp, error) {
	compiledRegex := make([]*regexp.Regexp, 0, len(values))
	for i := range values {
		re, err := regexp.Compile(values[i])
		if err != nil {
			return nil, fmt.Errorf("failed to compile include-cmdline-regex %q: %w", values[i], err)
		}
		compiledRegex = append(compiledRegex, re)
	}

	return compiledRegex, nil
}

func appendCSV(dst *[]string) func(string) error {
	return func(s string) error {
		for _, part := range strings.Split(s, ",") {
			if trimmed := strings.TrimSpace(part); trimmed != "" {
				*dst = append(*dst, trimmed)
			}
		}
		return nil
	}
}

func appendCSVInt32(dst *[]int32) func(string) error {
	return func(s string) error {
		for _, part := range strings.Split(s, ",") {
			trimmed := strings.TrimSpace(part)
			if trimmed == "" {
				continue
			}
			v, err := strconv.ParseInt(trimmed, 10, 32)
			if err != nil {
				return fmt.Errorf("failed to parse pid %q: %w", trimmed, err)
			}
			*dst = append(*dst, int32(v))
		}
		return nil
	}
}
