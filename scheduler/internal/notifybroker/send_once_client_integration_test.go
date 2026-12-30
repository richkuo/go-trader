//go:build linux

package notifybroker

import (
	"context"
	"testing"
	"time"
)

const helloSendOnce = `{"discord_user_id":"111","discord":true,"telegram":true,"github":false,"capabilities":["discord.command_policy.v1","cancel.v1","send_once.v1"]}`

func goSendOnce(c *Client, timeout time.Duration) chan SendOnceResponse {
	ch := make(chan SendOnceResponse, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		ch <- c.SendOnce(ctx, OpDiscordSendOnce, DiscordSendOnceRequest{Destination: "123", DM: true, Content: "x"})
	}()
	return ch
}

func waitSendOnce(t *testing.T, ch chan SendOnceResponse) SendOnceResponse {
	t.Helper()
	select {
	case r := <-ch:
		return r
	case <-time.After(10 * time.Second):
		t.Fatal("SendOnce never returned")
		return SendOnceResponse{}
	}
}

func TestNotifyBrokerSendOnceNeedsTheCapabilityAndReportsOneOutcome(t *testing.T) {
	fake, sock := startFakeBrokerSocket(t)
	c := newTestClient(t, sock, nil)
	old, _ := readyClient(t, c, fake, helloReadyV1)
	if r := waitSendOnce(t, goSendOnce(c, time.Second)); r.Outcome != SendOutcomeFailed {
		t.Fatalf("an older broker: want a definite failure, got %+v", r)
	}
	old.expectQuiet(t, 200*time.Millisecond)
	t.Log("case: a broker without send_once.v1 received no frame and the attempt is a definite failure")

	old.conn.Close()
	waitUnready(t, c, "after the old broker closed")
	conn, _ := readyClient(t, c, fake, helloSendOnce)

	call := goSendOnce(c, 5*time.Second)
	req := conn.next(t)
	if req.Op != OpDiscordSendOnce {
		t.Fatalf("op = %s", req.Op)
	}
	conn.reply(t, req, `{"outcome":"delivered"}`, "")
	if r := waitSendOnce(t, call); r.Outcome != SendOutcomeDelivered {
		t.Fatalf("delivered reply: got %+v", r)
	}

	call = goSendOnce(c, 5*time.Second)
	conn.reply(t, conn.next(t), "", "destination: not a Discord identifier")
	if r := waitSendOnce(t, call); r.Outcome != SendOutcomeFailed {
		t.Fatalf("a refused request: want failed, got %+v", r)
	}

	call = goSendOnce(c, 300*time.Millisecond)
	late := conn.next(t)
	if r := waitSendOnce(t, call); r.Outcome != SendOutcomeUnknown {
		t.Fatalf("no reply before the bound: want unknown, got %+v", r)
	}
	conn.expectQuiet(t, 200*time.Millisecond)
	t.Log("case: an unanswered request is unknown and is never sent again")

	conn.reply(t, late, `{"outcome":"delivered"}`, "")
	call = goSendOnce(c, 5*time.Second)
	conn.reply(t, conn.next(t), `{"outcome":"failed"}`, "")
	if r := waitSendOnce(t, call); r.Outcome != SendOutcomeFailed {
		t.Fatalf("a late reply reached another attempt: %+v", r)
	}

	wire := c.Snapshot().conn
	wire.wmu.Lock()
	call = goSendOnce(c, 100*time.Millisecond)
	time.Sleep(300 * time.Millisecond)
	wire.wmu.Unlock()
	if r := waitSendOnce(t, call); r.Outcome != SendOutcomeUnknown {
		t.Fatalf("an attempt that expired before the write: want unknown, got %+v", r)
	}
	conn.expectQuiet(t, 200*time.Millisecond)
	t.Log("case: an attempt that expires before the write sends no frame")

	call = goSendOnce(c, 5*time.Second)
	conn.next(t)
	conn.conn.Close()
	if r := waitSendOnce(t, call); r.Outcome != SendOutcomeUnknown {
		t.Fatalf("a connection lost after the request: want unknown, got %+v", r)
	}
}
