package main

import (
	"fmt"
	"maps"
	"strings"
	"time"
)

const (
	feedDemandStaleAfter   = feedBudgetWindow
	feedDemandRefreshEvery = 15 * time.Second
	feedDemandMaxHosts     = 16
)

type feedHostDemand struct {
	Protective int64 `json:"protective"`
	Action     int64 `json:"action"`
}

func (d feedHostDemand) sum() int64 { return d.Protective + d.Action }

func (d feedHostDemand) plus(e feedHostDemand) feedHostDemand {
	return feedHostDemand{Protective: d.Protective + e.Protective, Action: d.Action + e.Action}
}

type feedAuthDemand struct {
	Known bool                      `json:"known"`
	AtNs  int64                     `json:"at_boot_ns"`
	Hosts map[string]feedHostDemand `json:"hosts,omitempty"`
}

func (d *feedAuthDemand) issue() string {
	if d == nil {
		return ""
	}
	if d.AtNs < 0 || len(d.Hosts) > feedDemandMaxHosts {
		return "has an invalid demand"
	}
	for _, h := range d.Hosts {
		if h.Protective < 0 || h.Protective > feedAuthorityMaxDebt || h.Action < 0 || h.Action > feedAuthorityMaxDebt {
			return "has an invalid demand"
		}
	}
	return ""
}

func (d *feedAuthDemand) equal(e *feedAuthDemand) bool {
	if d == nil || e == nil {
		return d == e
	}
	return d.Known == e.Known && d.AtNs == e.AtNs && maps.Equal(d.Hosts, e.Hosts)
}

func (d *feedAuthDemand) clone() *feedAuthDemand {
	if d == nil {
		return nil
	}
	out := *d
	out.Hosts = maps.Clone(d.Hosts)
	return &out
}

func (d *feedAuthDemand) hosts() map[string]feedHostDemand {
	if d == nil {
		return nil
	}
	return d.Hosts
}

func (d *feedAuthDemand) fresh(nowNs int64) bool {
	age := nowNs - d.AtNs
	return d.Known && age >= 0 && age <= int64(feedDemandStaleAfter)
}

type feedSharedDemandStatus struct {
	Known bool                      `json:"known"`
	AgeS  int64                     `json:"age_s"`
	Stale bool                      `json:"stale"`
	Hosts map[string]feedHostDemand `json:"hosts"`
}

func (d *feedAuthDemand) status(nowNs int64) *feedSharedDemandStatus {
	if d == nil {
		return nil
	}
	return &feedSharedDemandStatus{Known: d.Known, AgeS: max(nowNs-d.AtNs, 0) / int64(time.Second), Stale: !d.fresh(nowNs), Hosts: maps.Clone(d.Hosts)}
}

func (a *feedWeightAuthority) setDemand(d *feedAuthDemand) {
	if d = d.clone(); d != nil {
		if now, err := readFeedBoot(a.clock); err == nil {
			d.AtNs = now.Ns
		} else {
			d.Known = false
		}
	}
	a.stateMu.Lock()
	a.demand = d
	a.stateMu.Unlock()
}

func (a *feedWeightAuthority) currentDemand() *feedAuthDemand {
	a.stateMu.Lock()
	defer a.stateMu.Unlock()
	return a.demand.clone()
}

func (o *feedAuthOwner) remainingDemand(host string) feedHostDemand {
	if !o.Active || o.Demand == nil {
		return feedHostDemand{}
	}
	d := o.Demand.Hosts[host]
	for _, p := range o.Permits {
		d = d.less(p.Host == host, p.Protective, p.Action, p.Cost)
	}
	for _, c := range o.Charges {
		d = d.less(c.Host == host, c.Protective, c.Action, c.Weight)
	}
	return feedHostDemand{Protective: max(d.Protective, 0), Action: max(d.Action, 0)}
}

func (d feedHostDemand) less(onHost, protective, action bool, weight int) feedHostDemand {
	switch {
	case !onHost:
	case action:
		d.Action -= int64(weight)
	case protective:
		d.Protective -= int64(weight)
	}
	return d
}

func (rec *feedAuthRecord) demandOn(host string, nowNs int64, own *feedAuthOwner) (total, other feedHostDemand) {
	for _, o := range rec.rows() {
		d := o.remainingDemand(host)
		total = total.plus(d)
		if o != own {
			other = other.plus(d)
		}
	}
	return total, other
}

func (rec *feedAuthRecord) staleDemand(nowNs int64, own *feedAuthOwner) []string {
	var out []string
	note := func(key string, o *feedAuthOwner) {
		if o == own && o.Demand != nil && !o.Demand.Known {
			return
		}
		if o.Active && o.Demand != nil && !o.Demand.fresh(nowNs) {
			state := "unknown"
			if o.Demand.Known {
				state = fmt.Sprintf("%ds old", (nowNs-o.Demand.AtNs)/int64(time.Second))
			}
			out = append(out, fmt.Sprintf("%s (%s, pid %d, demand %s)", key, o.ConfigPath, o.PID, state))
		}
	}
	for _, k := range rec.sortedOwnerKeys() {
		note(k, rec.Owners[k])
	}
	for _, k := range rec.sortedMemberSlots() {
		note(k, rec.Members[k])
	}
	return out
}

func (a *feedWeightAuthority) admissionRefusal(t *feedAuthTx, p *feedRequestPermit, used int64) *feedWeightRefusal {
	if p.mustSend {
		return nil
	}
	capacity := t.rec.capacity()
	demand, _ := t.rec.demandOn(p.host, t.now.Ns, nil)
	keep := demand.Action
	if !p.protective {
		if stale := t.rec.staleDemand(t.now.Ns, t.owner()); len(stale) > 0 {
			return feedSharedRefusal(feedWeightCauseSharedHold, fmt.Sprintf("the protective demand of %s is not current, so ordinary sends are held until it is published again or that program stops", strings.Join(stale, ", ")))
		}
		keep = demand.sum()
	}
	keep = max(keep, int64(p.protectiveKeep))
	if used+int64(p.cost)+keep <= capacity {
		return nil
	}
	if used == 0 && a.service && int64(p.cost) <= capacity {
		return nil
	}
	cost := fmt.Sprintf("cost %d", p.cost)
	if keep > 0 {
		cost += fmt.Sprintf(" with %d kept for protective work", keep)
	}
	return feedSharedRefusal(feedWeightCauseSharedExhausted, fmt.Sprintf("%s does not fit %d of %d shared weight used on %s by every owner in the last %s (common reserve %d)",
		cost, used, capacity, p.host, feedBudgetWindow, t.rec.commonReserve()))
}
