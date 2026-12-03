package sip

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ghettovoice/gosip/log"
	"github.com/ghettovoice/gosip/sip"
	"github.com/ghettovoice/gosip/sip/parser"
)

func parseTestResponse(t *testing.T, raw string) sip.Response {
	t.Helper()
	msg, err := parser.ParseMessage([]byte(raw), log.NewDefaultLogrusLogger())
	if err != nil {
		t.Fatalf("failed to parse SIP response: %v", err)
	}
	res, ok := msg.(sip.Response)
	if !ok {
		t.Fatalf("expected sip.Response, got %T", msg)
	}
	return res
}

func TestExtractResponseExpires(t *testing.T) {
	t.Run("Expires header", func(t *testing.T) {
		raw := "SIP/2.0 200 OK\r\n" +
			"Via: SIP/2.0/UDP 1.2.3.4:5060;branch=z9hG4bK123\r\n" +
			"From: <sip:79261234567@multifon.ru>;tag=1\r\n" +
			"To: <sip:79261234567@multifon.ru>;tag=2\r\n" +
			"Call-ID: 123@1.2.3.4\r\n" +
			"CSeq: 2 REGISTER\r\n" +
			"Expires: 3600\r\n" +
			"Content-Length: 0\r\n\r\n"

		res := parseTestResponse(t, raw)
		exp, ok := extractResponseExpires(res, "79261234567")
		if !ok || exp != 3600 {
			t.Fatalf("got exp=%d ok=%v, want 3600 true", exp, ok)
		}
	})

	t.Run("Contact expires parameter preferred for local user", func(t *testing.T) {
		raw := "SIP/2.0 200 OK\r\n" +
			"Via: SIP/2.0/UDP 1.2.3.4:5060;branch=z9hG4bK123\r\n" +
			"From: <sip:79261234567@multifon.ru>;tag=1\r\n" +
			"To: <sip:79261234567@multifon.ru>;tag=2\r\n" +
			"Call-ID: 123@1.2.3.4\r\n" +
			"CSeq: 2 REGISTER\r\n" +
			"Contact: <sip:other@10.0.0.1:5060>;expires=600\r\n" +
			"Contact: <sip:79261234567@1.2.3.4:5060>;expires=1800\r\n" +
			"Expires: 3600\r\n" +
			"Content-Length: 0\r\n\r\n"

		res := parseTestResponse(t, raw)
		exp, ok := extractResponseExpires(res, "79261234567")
		if !ok || exp != 1800 {
			t.Fatalf("got exp=%d ok=%v, want 1800 true", exp, ok)
		}
	})

	t.Run("No Expires", func(t *testing.T) {
		raw := "SIP/2.0 200 OK\r\n" +
			"Via: SIP/2.0/UDP 1.2.3.4:5060;branch=z9hG4bK123\r\n" +
			"From: <sip:79261234567@multifon.ru>;tag=1\r\n" +
			"To: <sip:79261234567@multifon.ru>;tag=2\r\n" +
			"Call-ID: 123@1.2.3.4\r\n" +
			"CSeq: 2 REGISTER\r\n" +
			"Content-Length: 0\r\n\r\n"

		res := parseTestResponse(t, raw)
		exp, ok := extractResponseExpires(res, "79261234567")
		if ok || exp != 0 {
			t.Fatalf("got exp=%d ok=%v, want 0 false", exp, ok)
		}
	})
}

func TestComputeAutoRegisterDelay(t *testing.T) {
	tests := []struct {
		exp  uint32
		has  bool
		want time.Duration
	}{
		{3600, true, 3580 * time.Second},
		{600, true, 580 * time.Second},
		{180, true, 160 * time.Second},
		{120, true, 100 * time.Second},
		{30, true, 15 * time.Second},
		{20, true, 10 * time.Second},
		{4, true, 5 * time.Second},
		{0, true, DefaultRegisterInterval},
		{0, false, DefaultRegisterInterval},
	}

	for _, tc := range tests {
		got := computeAutoRegisterDelay(tc.exp, tc.has)
		if got != tc.want {
			t.Errorf("computeAutoRegisterDelay(%d, %v) = %v, want %v", tc.exp, tc.has, got, tc.want)
		}
	}
}

func TestComputeAsIsRegisterDelay(t *testing.T) {
	tests := []struct {
		exp  uint32
		has  bool
		want time.Duration
	}{
		{180, true, 180 * time.Second},
		{160, true, 160 * time.Second},
		{100, true, 100 * time.Second},
		{70, true, 70 * time.Second},
		{60, true, 60 * time.Second},
		{0, true, DefaultRegisterInterval},
		{0, false, DefaultRegisterInterval},
	}

	for _, tc := range tests {
		got := computeAsIsRegisterDelay(tc.exp, tc.has)
		if got != tc.want {
			t.Errorf("computeAsIsRegisterDelay(%d, %v) = %v, want %v", tc.exp, tc.has, got, tc.want)
		}
	}
}

func TestCreateBaseRequestUserAgentAndRequestedExpires(t *testing.T) {
	c := &Client{
		host:             "multifon.ru",
		outboundProxy:    "sbc.megafon.ru",
		port:             5060,
		user:             "79261234567",
		userAgent:        DefaultUserAgent,
		registerMode:     RegisterModeAuto,
		registerInterval: DefaultRegisterInterval,
	}

	uri := &sip.SipUri{}
	uri.SetUser(sip.String{Str: c.user})
	uri.SetHost(c.host)
	req := c.createBaseRequest(sip.REGISTER, uri, uri, uri)

	uaHdrs := req.GetHeaders("User-Agent")
	if len(uaHdrs) != 1 || uaHdrs[0].Value() != DefaultUserAgent {
		t.Fatalf("unexpected User-Agent headers: %+v", uaHdrs)
	}
	if got := c.requestedExpiresSeconds(); got != 3600 {
		t.Fatalf("expected requestedExpiresSeconds=3600 in auto mode, got %d", got)
	}

	c.registerMode = RegisterModeAsIs
	c.serverExpires = 70
	c.hasServerExpires = true
	if got := c.requestedExpiresSeconds(); got != 3600 {
		t.Fatalf("expected requestedExpiresSeconds=3600 in asis mode, got %d", got)
	}
	if got := c.currentRegisterDelay(); got != 70*time.Second {
		t.Fatalf("expected currentRegisterDelay=70s in asis mode, got %v", got)
	}

	c.userAgent = "CustomSIP/2.0"
	c.registerMode = RegisterModeFixed
	c.registerInterval = 300 * time.Second
	req2 := c.createBaseRequest(sip.INVITE, uri, uri, uri)
	uaHdrs2 := req2.GetHeaders("User-Agent")
	if len(uaHdrs2) != 1 || uaHdrs2[0].Value() != "CustomSIP/2.0" {
		t.Fatalf("unexpected custom User-Agent headers: %+v", uaHdrs2)
	}
	if got := c.requestedExpiresSeconds(); got != 360 {
		t.Fatalf("expected requestedExpiresSeconds=360 for 300s interval, got %d", got)
	}
}

type fakeClientTx struct {
	responses chan sip.Response
	errs      chan error
	done      chan bool
	canceled  bool
}

func (f *fakeClientTx) Origin() sip.Request        { return nil }
func (f *fakeClientTx) Key() sip.TransactionKey    { return "test-tx" }
func (f *fakeClientTx) String() string             { return "fakeClientTx" }
func (f *fakeClientTx) Errors() <-chan error       { return f.errs }
func (f *fakeClientTx) Done() <-chan bool          { return f.done }
func (f *fakeClientTx) Responses() <-chan sip.Response { return f.responses }
func (f *fakeClientTx) Cancel() error {
	f.canceled = true
	return nil
}
func (f *fakeClientTx) OnAck(func(sip.Request))    {}
func (f *fakeClientTx) OnCancel(func(sip.Request)) {}

func TestWaitFinalResponse(t *testing.T) {
	trying := parseTestResponse(t, "SIP/2.0 100 Trying\r\nVia: SIP/2.0/UDP 1.2.3.4:5060;branch=z9hG4bK123\r\nFrom: <sip:a@b>;tag=1\r\nTo: <sip:c@b>\r\nCall-ID: 1@b\r\nCSeq: 1 INVITE\r\nContent-Length: 0\r\n\r\n")
	ok200 := parseTestResponse(t, "SIP/2.0 200 OK\r\nVia: SIP/2.0/UDP 1.2.3.4:5060;branch=z9hG4bK123\r\nFrom: <sip:a@b>;tag=1\r\nTo: <sip:c@b>;tag=2\r\nCall-ID: 1@b\r\nCSeq: 1 INVITE\r\nContent-Length: 0\r\n\r\n")

	t.Run("provisional then 200 OK", func(t *testing.T) {
		tx := &fakeClientTx{
			responses: make(chan sip.Response, 2),
			errs:      make(chan error),
			done:      make(chan bool),
		}
		tx.responses <- trying
		tx.responses <- ok200

		res, err := waitFinalResponse(context.Background(), tx, "Auth-INVITE", false)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.StatusCode() != 200 {
			t.Fatalf("expected 200, got %d", res.StatusCode())
		}
	})

	t.Run("timeout after provisional cancels transaction", func(t *testing.T) {
		tx := &fakeClientTx{
			responses: make(chan sip.Response, 1),
			errs:      make(chan error),
			done:      make(chan bool),
		}
		tx.responses <- trying

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		defer cancel()

		_, err := waitFinalResponse(ctx, tx, "Auth-INVITE", false)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected DeadlineExceeded, got %v", err)
		}
		if !tx.canceled {
			t.Fatalf("expected tx.Cancel() to be called on timeout")
		}
	})

	t.Run("closed responses channel returns error without panic", func(t *testing.T) {
		tx := &fakeClientTx{
			responses: make(chan sip.Response),
			errs:      make(chan error),
			done:      make(chan bool),
		}
		close(tx.responses)

		_, err := waitFinalResponse(context.Background(), tx, "INVITE", false)
		if err == nil {
			t.Fatalf("expected error on closed responses channel")
		}
	})

	t.Run("transaction error propagates", func(t *testing.T) {
		tx := &fakeClientTx{
			responses: make(chan sip.Response),
			errs:      make(chan error, 1),
			done:      make(chan bool),
		}
		wantErr := errors.New("network timeout")
		tx.errs <- wantErr

		_, err := waitFinalResponse(context.Background(), tx, "INVITE", false)
		if !errors.Is(err, wantErr) {
			t.Fatalf("expected %v, got %v", wantErr, err)
		}
	})
}
