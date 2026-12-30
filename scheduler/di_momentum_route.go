package main

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
)

type diMomentumDestination struct {
	BackendID string
	Backend   string
	Dest      string
	DM        bool
	notifier  Notifier
}

func (d diMomentumDestination) route() alertRoute {
	return alertRoute{BackendID: d.BackendID, Service: d.Backend, Dest: d.Dest, DM: d.DM, notifier: d.notifier}
}

func diMomentumContentLimitFor(dests []diMomentumDestination) int {
	limit := 0
	for _, d := range dests {
		n := defaultMessageLimit
		if l, ok := d.notifier.(messageLimiter); ok {
			n = l.messageLimit()
		}
		if limit == 0 || n < limit {
			limit = n
		}
	}
	return limit
}

type diMomentumRoutes struct {
	Destinations []diMomentumDestination
	Reasons      []string
}

func (r diMomentumRoutes) has(d diMomentumDestination) bool {
	for _, x := range r.Destinations {
		if x.BackendID == d.BackendID && x.Backend == d.Backend && x.Dest == d.Dest && x.DM == d.DM {
			return true
		}
	}
	return false
}

func diMomentumBackendName(b notifierBackend, i int, all []notifierBackend) string {
	name := b.serviceName()
	n := 0
	for _, o := range all {
		if o.serviceName() == name {
			n++
		}
	}
	if n > 1 {
		return fmt.Sprintf("%s#%d", name, i)
	}
	return name
}

func diMomentumPaperKey(k string) bool {
	return strings.Contains(k, paperChannelSuffix)
}

func diMomentumLiveDestinations(b notifierBackend) map[string]bool {
	out := make(map[string]bool)
	for _, m := range []map[string]string{b.channels, b.tradeAlertChannels, b.dmChannels} {
		for k, v := range m {
			if v = strings.TrimSpace(v); v != "" && !diMomentumPaperKey(k) {
				out[v] = true
			}
		}
	}
	if id := strings.TrimSpace(b.ownerID); id != "" {
		out[id] = true
	}
	return out
}

func diMomentumOtherPaperDestinations(b notifierBackend, strategies []StrategyConfig, own RiskPartition) map[string]bool {
	out := make(map[string]bool)
	add := func(v string) {
		if v = strings.TrimSpace(v); v != "" {
			out[v] = true
		}
	}
	for _, part := range activePartitions(strategies) {
		if part.IsLive() || part == own {
			continue
		}
		for _, dest := range b.partitionChannels[part] {
			add(dest)
		}
		for _, sc := range strategiesInPartition(strategies, part) {
			add(resolveTradeAlertChannel(b.tradeAlertChannels, b.channels, sc.Platform, sc.Type, false, sc.PaperSource))
			add(resolveTradeChannel(b.channels, sc.Platform, sc.Type, false, sc.PaperSource))
			for _, key := range paperChannelKeys(sc.Platform, sc.PaperSource) {
				add(b.tradeAlertChannels[key])
				add(b.channels[key])
				add(b.dmChannels[key])
			}
		}
	}
	return out
}

func resolveDIMomentumRoutes(n *MultiNotifier, strategies []StrategyConfig, sc StrategyConfig) diMomentumRoutes {
	var out diMomentumRoutes
	backends := n.snapshotBackends()
	if len(backends) == 0 {
		out.Reasons = append(out.Reasons, "no notification backend is configured")
		return out
	}
	live := isLiveArgs(sc.Args)
	part := partitionFor(sc)
	for i, b := range backends {
		name := diMomentumBackendName(b, i, backends)
		if live {
			dest := strings.TrimSpace(b.dmChannels[sc.Platform])
			if dest == "" {
				out.Reasons = append(out.Reasons, fmt.Sprintf("%s: no dm_channels[%q] owner direct message", name, sc.Platform))
				continue
			}
			out.Destinations = append(out.Destinations, diMomentumDestination{BackendID: b.identity, Backend: name, Dest: dest, DM: true, notifier: b.notifier})
			continue
		}
		key := paperChannelKeys(sc.Platform, sc.PaperSource)[0]
		dest := strings.TrimSpace(b.tradeAlertChannels[key])
		if dest == "" {
			dest = strings.TrimSpace(b.channels[key])
		}
		if dest == "" {
			out.Reasons = append(out.Reasons, fmt.Sprintf("%s: no trade_alert_channels[%q] or channels[%q]", name, key, key))
			continue
		}
		if diMomentumLiveDestinations(b)[dest] {
			out.Reasons = append(out.Reasons, fmt.Sprintf("%s: %s destination aliases a live destination", name, key))
			continue
		}
		if diMomentumOtherPaperDestinations(b, strategies, part)[dest] {
			out.Reasons = append(out.Reasons, fmt.Sprintf("%s: %s destination is shared with another paper partition", name, key))
			continue
		}
		out.Destinations = append(out.Destinations, diMomentumDestination{BackendID: b.identity, Backend: name, Dest: dest, notifier: b.notifier})
	}
	sort.Strings(out.Reasons)
	return out
}

type diMomentumMessageInput struct {
	StrategyID string
	Symbol     string
	Side       string
	Quantity   float64
	Live       bool
	Profile    DIMomentumProfile
	Obs        diMomentumObservation
	Mark       float64
	Stop       *diMomentumStopView
}

func diMomentumStopFor(live bool, pos diMomentumPositionCopy, mark float64) *diMomentumStopView {
	var stop *diMomentumStopView
	switch {
	case live && pos.StopLossOID > 0 && pos.StopLossTriggerPx > 0 && finitePositive(pos.StopLossTriggerPx):
		stop = &diMomentumStopView{Kind: "exchange_confirmed", Label: "stop (exchange-confirmed)", TriggerPx: pos.StopLossTriggerPx}
	case !live && pos.StopLossTriggerPx > 0 && finitePositive(pos.StopLossTriggerPx):
		stop = &diMomentumStopView{Kind: "paper_trigger", Label: "stop (paper trigger)", TriggerPx: pos.StopLossTriggerPx}
	default:
		return nil
	}
	if finitePositive(mark) {
		d := math.Abs(mark-stop.TriggerPx) / mark * 100
		stop.DistancePct = &d
	}
	return stop
}

func formatDIMomentumMessage(kind string, in diMomentumMessageInput) string {
	var b strings.Builder
	mode := "PAPER"
	if in.Live {
		mode = "LIVE"
	}
	if kind == diMomentumEventAdverse {
		fmt.Fprintf(&b, "Momentum warning (%s): %s %s %s turned against the position\n", mode, in.StrategyID, in.Symbol, strings.ToUpper(in.Side))
	} else {
		fmt.Fprintf(&b, "Momentum recovery (%s): %s %s %s is no longer against the position (now %s)\n", mode, in.StrategyID, in.Symbol, strings.ToUpper(in.Side), in.Obs.State)
	}
	fmt.Fprintf(&b, "Profile %s: %s, period %d, ADX threshold %g\n", in.Profile.Name, in.Profile.Timeframe, in.Profile.Period, in.Profile.threshold())
	fmt.Fprintf(&b, "ADX %.2f, +DI %.2f, -DI %.2f\n", in.Obs.ADX, in.Obs.PlusDI, in.Obs.MinusDI)
	fmt.Fprintf(&b, "Closed bar: %s UTC\n", time.UnixMilli(in.Obs.BoundaryMs).UTC().Format("2006-01-02 15:04"))
	fmt.Fprintf(&b, "Size: %g\n", in.Quantity)
	if finitePositive(in.Mark) {
		fmt.Fprintf(&b, "Mark: %s\n", formatDIMomentumPrice(in.Mark))
	}
	if in.Stop != nil {
		fmt.Fprintf(&b, "%s: %s", strings.ToUpper(in.Stop.Label[:1])+in.Stop.Label[1:], formatDIMomentumPrice(in.Stop.TriggerPx))
		if in.Stop.DistancePct != nil {
			fmt.Fprintf(&b, " (%.2f%% from mark)", *in.Stop.DistancePct)
		}
		b.WriteString("\n")
	}
	b.WriteString("Advisory only: no order, stop or size was changed.")
	return b.String()
}

func formatDIMomentumPrice(v float64) string {
	return strings.TrimRight(strings.TrimRight(fmt.Sprintf("%.6f", v), "0"), ".")
}
