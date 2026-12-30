package main

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	"trading-scheduler/internal/notifybroker"
)

type alertFeature int

const (
	alertFeatureFeed alertFeature = iota
	alertFeatureMomentum
	alertFeatureDisk
	alertFeatureCount
)

func (f alertFeature) String() string {
	switch f {
	case alertFeatureFeed:
		return "feed"
	case alertFeatureMomentum:
		return "momentum"
	case alertFeatureDisk:
		return "state disk"
	}
	return "unknown"
}

const (
	alertFeedQueueLimit     = 64
	alertMomentumQueueLimit = 16

	alertAttemptLimit = 10 * time.Second
	alertSettleLimit  = time.Second
	alertDrainLimit   = 10 * time.Second
)

type alertAdmissionState int

const (
	alertStopped alertAdmissionState = iota
	alertFull
	alertAccepted
)

type alertAdmission struct {
	State    alertAdmissionState
	Replaced bool
}

type alertResult struct {
	Outcome string
	Detail  string
}

type alertRequest struct {
	Feature    alertFeature
	Route      alertRoute
	Content    string
	ReplaceKey string
	OnResult   func(alertResult)
}

type alertLaneKey struct {
	backendID string
	dest      string
	dm        bool
}

func alertLaneKeyFor(r alertRoute) alertLaneKey {
	return alertLaneKey{backendID: r.BackendID, dest: r.Dest, dm: r.DM}
}

type alertLane struct {
	key     alertLaneKey
	route   alertRoute
	pending [alertFeatureCount][]*alertRequest
	last    alertFeature
	active  *alertRequest
}

type alertDeliveryService struct {
	attemptLimit time.Duration
	settleLimit  time.Duration
	drainLimit   time.Duration
	logf         func(format string, a ...any)

	feedCtx        context.Context
	cancelFeed     context.CancelFunc
	advisoryCtx    context.Context
	advisoryCancel context.CancelFunc
	stopOnce       sync.Once
	feedIdle       chan struct{}

	mu              sync.Mutex
	lanes           map[alertLaneKey]*alertLane
	feedOpen        int
	feedStopped     bool
	advisoryStopped bool
}

func newAlertDeliveryService(logf func(format string, a ...any)) *alertDeliveryService {
	s := &alertDeliveryService{
		attemptLimit: alertAttemptLimit,
		settleLimit:  alertSettleLimit,
		drainLimit:   alertDrainLimit,
		logf:         logf,
		lanes:        make(map[alertLaneKey]*alertLane),
		feedIdle:     make(chan struct{}),
	}
	if s.logf == nil {
		s.logf = func(format string, a ...any) { fmt.Printf("[alert-delivery] "+format+"\n", a...) }
	}
	s.feedCtx, s.cancelFeed = context.WithCancel(context.Background())
	s.advisoryCtx, s.advisoryCancel = context.WithCancel(context.Background())
	return s
}

func (s *alertDeliveryService) submit(req alertRequest) alertAdmission {
	if s == nil {
		return alertAdmission{State: alertStopped}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.feedStopped || (s.advisoryStopped && req.Feature != alertFeatureFeed) {
		return alertAdmission{State: alertStopped}
	}
	key := alertLaneKeyFor(req.Route)
	lane, running := s.lanes[key]
	if !running {
		lane = &alertLane{key: key, route: req.Route, last: alertFeatureCount - 1}
	}
	replaced := false
	if req.ReplaceKey != "" {
		replaced = s.takePendingLocked(lane, req.Feature, req.ReplaceKey)
	}
	queue := lane.pending[req.Feature]
	switch {
	case req.Feature == alertFeatureFeed && len(queue) >= alertFeedQueueLimit,
		req.Feature == alertFeatureMomentum && len(queue) >= alertMomentumQueueLimit:
		return alertAdmission{State: alertFull}
	}
	lane.pending[req.Feature] = append(queue, &req)
	if req.Feature == alertFeatureFeed {
		s.feedOpen++
	}
	if !running {
		s.lanes[key] = lane
		go s.runLane(lane)
	}
	return alertAdmission{State: alertAccepted, Replaced: replaced}
}

func (s *alertDeliveryService) takePendingLocked(lane *alertLane, feature alertFeature, replaceKey string) bool {
	i := slices.IndexFunc(lane.pending[feature], func(r *alertRequest) bool { return r.ReplaceKey == replaceKey })
	if i < 0 {
		return false
	}
	lane.pending[feature] = slices.Delete(lane.pending[feature], i, i+1)
	if feature == alertFeatureFeed {
		s.finishFeedLocked(1)
	}
	return true
}

func (s *alertDeliveryService) cancelPending(feature alertFeature, route alertRoute, replaceKey string) bool {
	if s == nil || replaceKey == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	lane := s.lanes[alertLaneKeyFor(route)]
	return lane != nil && s.takePendingLocked(lane, feature, replaceKey)
}

func (s *alertDeliveryService) next(lane *alertLane) *alertRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	lane.active = nil
	for i := range alertFeatureCount {
		feature := (lane.last + 1 + i) % alertFeatureCount
		queue := lane.pending[feature]
		if len(queue) == 0 {
			continue
		}
		req := queue[0]
		lane.pending[feature] = slices.Delete(queue, 0, 1)
		lane.last = feature
		lane.active = req
		return req
	}
	delete(s.lanes, lane.key)
	return nil
}

func (s *alertDeliveryService) runLane(lane *alertLane) {
	for {
		req := s.next(lane)
		if req == nil {
			return
		}
		s.serve(req)
	}
}

func (s *alertDeliveryService) serve(req *alertRequest) {
	parent := s.advisoryCtx
	if req.Feature == alertFeatureFeed {
		parent = s.feedCtx
	}
	ctx, cancel := context.WithTimeout(parent, s.attemptLimit)
	defer cancel()
	done := make(chan notifybroker.SendOnceResponse, 1)
	go transmitAlert(ctx, req, done)

	res, returned := s.await(ctx, done)
	s.report(req, res)
	if req.Feature == alertFeatureFeed {
		s.mu.Lock()
		s.finishFeedLocked(1)
		s.mu.Unlock()
	}
	if returned {
		return
	}
	s.logf("%s: a %s send ignored its cancellation; later messages for this destination wait until it returns", req.Route, req.Feature)
	<-done
}

func transmitAlert(ctx context.Context, req *alertRequest, done chan<- notifybroker.SendOnceResponse) {
	res := notifybroker.SendOnceResponse{Outcome: notifybroker.SendOutcomeUnknown, Detail: "the transport stopped without a result"}
	defer func() {
		if r := recover(); r != nil {
			res.Detail = fmt.Sprintf("the transport stopped by a panic: %v", r)
		}
		done <- res
	}()
	res = sendAlertOnce(ctx, req.Route, req.Content)
}

func (s *alertDeliveryService) await(ctx context.Context, done <-chan notifybroker.SendOnceResponse) (notifybroker.SendOnceResponse, bool) {
	select {
	case res := <-done:
		return res, true
	case <-ctx.Done():
	}
	settle := time.NewTimer(s.settleLimit)
	defer settle.Stop()
	select {
	case res := <-done:
		return res, true
	case <-settle.C:
	}
	return notifybroker.SendOnceResponse{Outcome: notifybroker.SendOutcomeUnknown, Detail: "the send did not finish: " + ctx.Err().Error()}, false
}

func (s *alertDeliveryService) report(req *alertRequest, res notifybroker.SendOnceResponse) {
	out := alertResult{Outcome: res.Outcome, Detail: processEgress.redact(res.Detail)}
	switch out.Outcome {
	case notifybroker.SendOutcomeDelivered, notifybroker.SendOutcomeFailed, notifybroker.SendOutcomeUnknown:
	default:
		out = alertResult{Outcome: notifybroker.SendOutcomeUnknown, Detail: fmt.Sprintf("the transport returned outcome %q", res.Outcome)}
	}
	defer func() {
		if r := recover(); r != nil {
			s.logf("%s: the %s result handler stopped by a panic: %v", req.Route, req.Feature, r)
		}
	}()
	if req.OnResult != nil {
		req.OnResult(out)
	}
}

func (s *alertDeliveryService) finishFeedLocked(n int) {
	s.feedOpen -= n
	if s.feedStopped && s.feedOpen == 0 && n > 0 {
		close(s.feedIdle)
	}
}

func (s *alertDeliveryService) cancelAdvisory() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.advisoryStopped = true
	var lines []string
	for _, lane := range s.lanes {
		for _, feature := range []alertFeature{alertFeatureMomentum, alertFeatureDisk} {
			if n := len(lane.pending[feature]); n > 0 {
				lines = append(lines, fmt.Sprintf("%s: shutdown dropped %d pending %s message(s)", lane.route, n, feature))
				lane.pending[feature] = nil
			}
		}
	}
	s.mu.Unlock()
	s.advisoryCancel()
	s.logSorted(lines)
}

func (s *alertDeliveryService) stop() {
	if s == nil {
		return
	}
	s.stopOnce.Do(func() {
		deadline := time.NewTimer(s.drainLimit)
		defer deadline.Stop()
		s.cancelAdvisory()
		s.mu.Lock()
		s.feedStopped = true
		open := s.feedOpen
		s.mu.Unlock()
		if open > 0 {
			select {
			case <-s.feedIdle:
			case <-deadline.C:
				s.abandonFeed()
			}
		}
		s.cancelFeed()
	})
}

func (s *alertDeliveryService) abandonFeed() {
	s.mu.Lock()
	var lines []string
	for _, lane := range s.lanes {
		pending, active := len(lane.pending[alertFeatureFeed]), 0
		if lane.active != nil && lane.active.Feature == alertFeatureFeed {
			active = 1
		}
		if pending+active > 0 {
			lines = append(lines, fmt.Sprintf("%s: feed alerts unfinished at the %s shutdown deadline: %d pending, %d active", lane.route, s.drainLimit, pending, active))
		}
		lane.pending[alertFeatureFeed] = nil
		s.finishFeedLocked(pending)
	}
	s.mu.Unlock()
	s.logSorted(lines)
}

func (s *alertDeliveryService) logSorted(lines []string) {
	slices.Sort(lines)
	for _, line := range lines {
		s.logf("%s", line)
	}
}
