package vk

import (
	"encoding/json"
	"time"

	"github.com/bsommers/k3freebsd/pkg/contracts"
	dto "github.com/prometheus/client_model/go"
	"google.golang.org/protobuf/proto"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	statsv1alpha1 "k8s.io/kubelet/pkg/apis/stats/v1alpha1"
)

// BuildStatsSummaryStruct translates contracts.NodeStats into the upstream Kubelet
// stats/v1alpha1.Summary struct consumed by metrics-server and k9s Pulses.
func BuildStatsSummaryStruct(ns *contracts.NodeStats) *statsv1alpha1.Summary {
	now := metav1.NewTime(time.Now().UTC())
	nodeNano := ns.UsageNanoCores
	nodeCoreSec := ns.UsageCoreNanoSecs
	nodeWS := ns.WorkingSetBytes

	nodeMem := &statsv1alpha1.MemoryStats{
		Time:            now,
		WorkingSetBytes: &nodeWS,
	}
	if ns.AvailableMemBytes > 0 {
		avail := ns.AvailableMemBytes
		nodeMem.AvailableBytes = &avail
	}

	var nodeFs *statsv1alpha1.FsStats
	if ns.FsCapacityBytes > 0 || ns.FsAvailableBytes > 0 || ns.FsUsedBytes > 0 {
		avail := ns.FsAvailableBytes
		capB := ns.FsCapacityBytes
		used := ns.FsUsedBytes
		nodeFs = &statsv1alpha1.FsStats{
			Time:           now,
			AvailableBytes: &avail,
			CapacityBytes:  &capB,
			UsedBytes:      &used,
		}
	}

	summary := &statsv1alpha1.Summary{
		Node: statsv1alpha1.NodeStats{
			NodeName:  ns.NodeName,
			StartTime: metav1.NewTime(ns.StartTime.UTC()),
			CPU: &statsv1alpha1.CPUStats{
				Time:                 now,
				UsageNanoCores:       &nodeNano,
				UsageCoreNanoSeconds: &nodeCoreSec,
			},
			Memory: nodeMem,
			Fs:     nodeFs,
		},
		Pods: make([]statsv1alpha1.PodStats, 0, len(ns.Pods)),
	}

	for _, p := range ns.Pods {
		var podNano, podCoreSec, podWS, podRSS uint64
		ctrs := make([]statsv1alpha1.ContainerStats, 0, len(p.Containers))
		for _, c := range p.Containers {
			nc := c.UsageNanoCores
			cs := c.UsageCoreNanoSecs
			ws := c.WorkingSetBytes
			rss := c.RSSBytes
			podNano += nc
			podCoreSec += cs
			podWS += ws
			podRSS += rss

			cStat := statsv1alpha1.ContainerStats{
				Name:      c.Name,
				StartTime: metav1.NewTime(c.StartTime.UTC()),
				CPU: &statsv1alpha1.CPUStats{
					Time:                 now,
					UsageNanoCores:       &nc,
					UsageCoreNanoSeconds: &cs,
				},
				Memory: &statsv1alpha1.MemoryStats{
					Time:            now,
					WorkingSetBytes: &ws,
					RSSBytes:        &rss,
				},
			}
			if c.RootfsUsedBytes > 0 || c.RootfsCapBytes > 0 {
				rfUsed := c.RootfsUsedBytes
				rfCap := c.RootfsCapBytes
				cStat.Rootfs = &statsv1alpha1.FsStats{
					Time:          now,
					UsedBytes:     &rfUsed,
					CapacityBytes: &rfCap,
				}
			}
			if c.LogsUsedBytes > 0 {
				logsUsed := c.LogsUsedBytes
				cStat.Logs = &statsv1alpha1.FsStats{
					Time:      now,
					UsedBytes: &logsUsed,
				}
			}
			ctrs = append(ctrs, cStat)
		}

		podStat := statsv1alpha1.PodStats{
			PodRef: statsv1alpha1.PodReference{
				Name:      p.Name,
				Namespace: p.Namespace,
				UID:       p.PodUID,
			},
			StartTime:  metav1.NewTime(p.StartTime.UTC()),
			Containers: ctrs,
			CPU: &statsv1alpha1.CPUStats{
				Time:                 now,
				UsageNanoCores:       &podNano,
				UsageCoreNanoSeconds: &podCoreSec,
			},
			Memory: &statsv1alpha1.MemoryStats{
				Time:            now,
				WorkingSetBytes: &podWS,
				RSSBytes:        &podRSS,
			},
		}

		if p.EphemeralUsedByte > 0 || p.EphemeralCapByte > 0 {
			ephUsed := p.EphemeralUsedByte
			ephCap := p.EphemeralCapByte
			var ephAvail uint64
			if ephCap > ephUsed {
				ephAvail = ephCap - ephUsed
			}
			podStat.EphemeralStorage = &statsv1alpha1.FsStats{
				Time:           now,
				AvailableBytes: &ephAvail,
				CapacityBytes:  &ephCap,
				UsedBytes:      &ephUsed,
			}
		}

		if p.RxBytes > 0 || p.TxBytes > 0 {
			rx := p.RxBytes
			tx := p.TxBytes
			ifStat := statsv1alpha1.InterfaceStats{
				Name:    "eth0",
				RxBytes: &rx,
				TxBytes: &tx,
			}
			podStat.Network = &statsv1alpha1.NetworkStats{
				Time:           now,
				InterfaceStats: ifStat,
				Interfaces:     []statsv1alpha1.InterfaceStats{ifStat},
			}
		}

		summary.Pods = append(summary.Pods, podStat)
	}

	return summary
}

// BuildStatsSummary serializes contracts.NodeStats into Kubelet stats/v1alpha1 JSON.
func BuildStatsSummary(ns *contracts.NodeStats) ([]byte, error) {
	if ns == nil {
		return nil, wrapCodedErr(contracts.NewError(contracts.ErrInvalidSpec, "node stats is nil", nil))
	}
	return json.Marshal(BuildStatsSummaryStruct(ns))
}

// BuildMetricsResourceFamilies converts contracts.NodeStats into Prometheus MetricFamily slices
// for kubelet /metrics/resource consumed by metrics-server v0.6+.
func BuildMetricsResourceFamilies(ns *contracts.NodeStats) []*dto.MetricFamily {
	nowMs := time.Now().UTC().UnixMilli()
	cpuSec := float64(ns.UsageCoreNanoSecs) / 1e9
	if cpuSec <= 0 {
		cpuSec = 0.001
	}
	memBytes := float64(ns.WorkingSetBytes)
	if memBytes <= 0 {
		memBytes = 4096
	}

	families := []*dto.MetricFamily{
		{
			Name: proto.String("node_cpu_usage_seconds_total"),
			Help: proto.String("Cumulative cpu time consumed by the node in core-seconds"),
			Type: dto.MetricType_COUNTER.Enum(),
			Metric: []*dto.Metric{{
				TimestampMs: proto.Int64(nowMs),
				Counter:     &dto.Counter{Value: proto.Float64(cpuSec)},
			}},
		},
		{
			Name: proto.String("node_memory_working_set_bytes"),
			Help: proto.String("Current working set of the node in bytes"),
			Type: dto.MetricType_GAUGE.Enum(),
			Metric: []*dto.Metric{{
				TimestampMs: proto.Int64(nowMs),
				Gauge:       &dto.Gauge{Value: proto.Float64(memBytes)},
			}},
		},
	}

	var ctrCPU, ctrMem, ctrStart []*dto.Metric
	for _, p := range ns.Pods {
		for _, c := range p.Containers {
			labels := []*dto.LabelPair{
				{Name: proto.String("container"), Value: proto.String(c.Name)},
				{Name: proto.String("namespace"), Value: proto.String(p.Namespace)},
				{Name: proto.String("pod"), Value: proto.String(p.Name)},
			}
			cCPU := float64(c.UsageCoreNanoSecs) / 1e9
			if cCPU <= 0 {
				// metrics-server drops containers whose cumulative CPU counter is 0
				cCPU = 0.001
			}
			cMem := float64(c.WorkingSetBytes)
			if cMem <= 0 {
				cMem = 4096
			}
			startSec := float64(c.StartTime.UTC().Unix())
			if startSec <= 0 {
				startSec = float64(p.StartTime.UTC().Unix())
			}
			ctrCPU = append(ctrCPU, &dto.Metric{
				Label:       labels,
				TimestampMs: proto.Int64(nowMs),
				Counter:     &dto.Counter{Value: proto.Float64(cCPU)},
			})
			ctrMem = append(ctrMem, &dto.Metric{
				Label:       labels,
				TimestampMs: proto.Int64(nowMs),
				Gauge:       &dto.Gauge{Value: proto.Float64(cMem)},
			})
			ctrStart = append(ctrStart, &dto.Metric{
				Label:       labels,
				TimestampMs: proto.Int64(nowMs),
				Gauge:       &dto.Gauge{Value: proto.Float64(startSec)},
			})
		}
	}

	if len(ctrCPU) > 0 {
		families = append(families,
			&dto.MetricFamily{
				Name:   proto.String("container_cpu_usage_seconds_total"),
				Help:   proto.String("Cumulative cpu time consumed by the container in core-seconds"),
				Type:   dto.MetricType_COUNTER.Enum(),
				Metric: ctrCPU,
			},
			&dto.MetricFamily{
				Name:   proto.String("container_memory_working_set_bytes"),
				Help:   proto.String("Current working set of the container in bytes"),
				Type:   dto.MetricType_GAUGE.Enum(),
				Metric: ctrMem,
			},
			&dto.MetricFamily{
				Name:   proto.String("container_start_time_seconds"),
				Help:   proto.String("Start time of the container since unix epoch in seconds"),
				Type:   dto.MetricType_GAUGE.Enum(),
				Metric: ctrStart,
			},
		)
	}
	return families
}
