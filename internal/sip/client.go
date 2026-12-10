package sip

import (
	"context"
	"crypto/md5"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ghettovoice/gosip"
	"github.com/ghettovoice/gosip/log"
	"github.com/ghettovoice/gosip/sip"
)

const (
	DefaultUserAgent        = "eMotion_Android/9_OS_4.1.6 (belle-sip/1.6.3)"
	DefaultRegisterInterval = 120 * time.Second
)

type RegisterMode string

const (
	RegisterModeFixed RegisterMode = "fixed"
	RegisterModeAuto  RegisterMode = "auto"
	RegisterModeAsIs  RegisterMode = "asis"
)

type Options struct {
	Host             string
	OutboundProxy    string
	Port             int
	User             string
	Password         string
	UserAgent        string
	RegisterMode     RegisterMode
	RegisterInterval time.Duration
	Debug            bool
}

type Client struct {
	ua               gosip.Server
	host             string // Domain/Realm (e.g., multifon.ru)
	outboundProxy    string // Registrar (e.g., sbc.megafon.ru)
	port             int
	user             string
	password         string
	userAgent        string
	registerMode     RegisterMode
	registerInterval time.Duration

	publicIP         string
	publicPort       int
	serverExpires    uint32
	hasServerExpires bool
	mu               sync.RWMutex

	ctx    context.Context
	cancel context.CancelFunc
	debug  bool

	// Callback for critical system errors (SBC failures, registration loss)
	OnError func(err error)

	// Auth state for RFC 2617/7616 compliance
	authMu    sync.Mutex
	ncCounter uint32
	lastNonce string
}

func NewClient(opts Options) (*Client, error) {
	logger := log.NewDefaultLogrusLogger()
	if !opts.Debug {
		logger.SetLevel(uint32(log.ErrorLevel))
	}

	userAgent := strings.TrimSpace(opts.UserAgent)
	if userAgent == "" {
		userAgent = DefaultUserAgent
	}

	regMode := opts.RegisterMode
	if regMode == "" {
		regMode = RegisterModeFixed
	}

	regInterval := opts.RegisterInterval
	if regMode == RegisterModeFixed && regInterval <= 0 {
		regInterval = DefaultRegisterInterval
	}

	ua := gosip.NewServer(gosip.ServerConfig{
		UserAgent: userAgent,
	}, nil, nil, logger)

	if err := ua.Listen("udp", "0.0.0.0:5060"); err != nil {
		return nil, fmt.Errorf("sip listen error: %w", err)
	}

	// Register handler for incoming BYE (remote hangup)
	ua.OnRequest(sip.BYE, func(req sip.Request, tx sip.ServerTransaction) {
		res := sip.NewResponseFromRequest("", req, 200, "OK", "")
		tx.Respond(res)
	})

	ctx, cancel := context.WithCancel(context.Background())
	c := &Client{
		ua:               ua,
		host:             opts.Host,
		outboundProxy:    opts.OutboundProxy,
		port:             opts.Port,
		user:             opts.User,
		password:         opts.Password,
		userAgent:        userAgent,
		registerMode:     regMode,
		registerInterval: regInterval,
		ctx:              ctx,
		cancel:           cancel,
		debug:            opts.Debug,
	}

	return c, nil
}

func (c *Client) Start() {
	go func() {
		delay := c.currentRegisterDelay()
		fmt.Printf("[SIP] Periodic registration started (mode=%s, next in %v, user-agent=%q)\n", c.registerMode, delay, c.userAgent)

		timer := time.NewTimer(delay)
		defer timer.Stop()

		consecutiveFailures := 0
		for {
			select {
			case <-timer.C:
				ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				if err := c.Register(ctx); err != nil {
					fmt.Printf("Periodic registration failed: %v\n", err)
					if c.OnError != nil {
						c.OnError(fmt.Errorf("SIP Registration failed: %w", err))
					}

					// RFC-compliant backoff: double the delay on failure to avoid flooding SBC during IP bans
					if consecutiveFailures == 0 && delay > DefaultRegisterInterval {
						delay = DefaultRegisterInterval
					} else {
						delay *= 2
					}
					consecutiveFailures++
					if delay > 30*time.Minute {
						delay = 30 * time.Minute
					}
					fmt.Printf("Retrying registration in %v to recover from potential temporary ban\n", delay)
				} else {
					consecutiveFailures = 0
					delay = c.currentRegisterDelay()
					fmt.Printf("[SIP] Periodic registration 200 OK (%s, next in %v)\n", c.serverExpiresString(), delay)
				}
				cancel()
				timer.Reset(delay)
			case <-c.ctx.Done():
				return
			}
		}
	}()
}

func (c *Client) Close() {
	c.cancel()
	c.ua.Shutdown()
}

func (c *Client) Register(ctx context.Context) error {
	userUri := &sip.SipUri{}
	userUri.SetUser(sip.String{Str: c.user})
	userUri.SetHost(c.host)

	domainUri := &sip.SipUri{}
	domainUri.SetHost(c.host)

	req := c.createBaseRequest(sip.REGISTER, userUri, userUri, domainUri)
	expires := sip.Expires(c.requestedExpiresSeconds())
	req.AppendHeader(&expires)

	return c.doRequestWithAuth(ctx, req)
}

func (c *Client) requestedExpiresSeconds() uint32 {
	if c.registerMode == RegisterModeAuto || c.registerMode == RegisterModeAsIs {
		return 3600
	}
	reqExp := uint32(c.registerInterval.Seconds()) + 60
	if reqExp < 180 {
		reqExp = 180
	}
	return reqExp
}

func (c *Client) currentRegisterDelay() time.Duration {
	if c.registerMode != RegisterModeAuto && c.registerMode != RegisterModeAsIs {
		return c.registerInterval
	}
	c.mu.RLock()
	exp := c.serverExpires
	hasExp := c.hasServerExpires
	c.mu.RUnlock()

	if c.registerMode == RegisterModeAsIs {
		return computeAsIsRegisterDelay(exp, hasExp)
	}
	return computeAutoRegisterDelay(exp, hasExp)
}

func computeAsIsRegisterDelay(serverExpires uint32, hasExpires bool) time.Duration {
	if !hasExpires || serverExpires == 0 {
		return DefaultRegisterInterval
	}
	return time.Duration(serverExpires) * time.Second
}

func computeAutoRegisterDelay(serverExpires uint32, hasExpires bool) time.Duration {
	if !hasExpires || serverExpires == 0 {
		return DefaultRegisterInterval
	}
	if serverExpires > 35 {
		return time.Duration(serverExpires-20) * time.Second
	}
	if serverExpires > 20 {
		return time.Duration(serverExpires-15) * time.Second
	}
	half := time.Duration(serverExpires/2) * time.Second
	if half < 5*time.Second {
		return 5 * time.Second
	}
	return half
}

func (c *Client) OpenBarrier(ctx context.Context, phoneNumber string) error {
	err := c.openBarrierInternal(ctx, phoneNumber)
	if err != nil && strings.Contains(err.Error(), "500") {
		// Megafon Multifon occasionally glitches with 500 error when session state is stale.
		// Attempting a re-registration to refresh SBC session and then retrying once.
		fmt.Printf("[SIP] Received 500 error, attempting re-registration to refresh session...\n")
		regCtx, regCancel := context.WithTimeout(context.Background(), 10*time.Second)
		_ = c.Register(regCtx)
		regCancel()

		// Small delay before retry
		select {
		case <-time.After(1 * time.Second):
		case <-ctx.Done():
			return ctx.Err()
		}
		return c.openBarrierInternal(ctx, phoneNumber)
	}
	return err
}

func (c *Client) openBarrierInternal(ctx context.Context, phoneNumber string) error {
	phoneNumber = strings.TrimPrefix(phoneNumber, "+")

	userUri := &sip.SipUri{}
	userUri.SetUser(sip.String{Str: c.user})
	userUri.SetHost(c.host)

	toUri := &sip.SipUri{}
	toUri.SetUser(sip.String{Str: phoneNumber})
	toUri.SetHost(c.host)

	ip := getLocalIP()
	c.mu.RLock()
	if c.publicIP != "" {
		ip = c.publicIP
	}
	c.mu.RUnlock()

	// Megafon Multifon requires a non-zero RTP port even if media is inactive.
	// We use a deterministic port based on the last digits of the barrier's phone.
	// This makes traffic patterns predictable for the SBC (e.g., ...258 -> 40258).
	portOffset := 0
	cleanPhone := strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, phoneNumber)
	if len(cleanPhone) >= 3 {
		fmt.Sscanf(cleanPhone[len(cleanPhone)-3:], "%d", &portOffset)
	}
	dummyRtpPort := 40000 + (portOffset % 1000)

	sdp := fmt.Sprintf("v=0\r\n"+
		"o=- %d %d IN IP4 %s\r\n"+
		"s=-\r\n"+
		"c=IN IP4 %s\r\n"+
		"t=0 0\r\n"+
		"m=audio %d RTP/AVP 8 0\r\n"+
		"a=rtpmap:8 PCMA/8000\r\n"+
		"a=rtpmap:0 PCMU/8000\r\n"+
		"a=sendonly\r\n"+
		"a=ptime:20\r\n", time.Now().Unix(), time.Now().Unix(), ip, ip, dummyRtpPort)

	req := c.createBaseRequest(sip.INVITE, userUri, toUri, toUri)
	req.AppendHeader(&sip.GenericHeader{HeaderName: "Allow", Contents: "INVITE, ACK, CANCEL, BYE, NOTIFY, REFER, MESSAGE, INFO, SUBSCRIBE"})
	contentType := sip.ContentType("application/sdp")
	req.AppendHeader(&contentType)
	req.SetBody(sdp, true)

	if c.debug {
		fmt.Printf("[SIP] Outgoing INVITE:\n%s\n", req.String())
	}

	tx, err := c.ua.Request(req)
	if err != nil {
		return err
	}

	res, err := waitFinalResponse(ctx, tx, "INVITE", c.debug)
	if err != nil {
		return err
	}

	var response sip.Response
	var lastReq sip.Request = req
	if res.StatusCode() == 401 || res.StatusCode() == 407 {
		authHeader := c.buildAuthHeader(res, string(sip.INVITE), req.Recipient().String())

		newReq := req.Clone().(sip.Request)
		newReq.AppendHeader(authHeader)
		if cseq, ok := newReq.CSeq(); ok {
			cseq.SeqNo++
		}

		if c.debug {
			fmt.Printf("[SIP] Outgoing Auth-INVITE:\n%s\n", newReq.String())
		}

		lastReq = newReq
		tx2, err := c.ua.Request(newReq)
		if err != nil {
			return err
		}

		response, err = waitFinalResponse(ctx, tx2, "Auth-INVITE", c.debug)
		if err != nil {
			return err
		}
	} else {
		response = res
	}

	if response.StatusCode() != 200 {
		return fmt.Errorf("call failed: %d %s", response.StatusCode(), response.Reason())
	}

	ack := sip.NewAckRequest("", lastReq, response, "", nil)
	c.ua.Send(ack)

	select {
	case <-time.After(1 * time.Second):
	case <-ctx.Done():
	}

	// Create BYE request within the same dialog
	bye := lastReq.Clone().(sip.Request)
	bye.SetMethod(sip.BYE)
	// Must use 'To' header from the response as it contains the required 'tag'
	if to, ok := response.To(); ok {
		bye.ReplaceHeaders(to.Name(), []sip.Header{to})
	}
	if cseq, ok := bye.CSeq(); ok {
		cseq.SeqNo++
		cseq.MethodName = sip.BYE
	}
	// Remove media headers and body
	bye.RemoveHeader("Content-Type")
	bye.RemoveHeader("Content-Length")
	bye.SetBody("", true)

	if c.debug {
		fmt.Printf("[SIP] Outgoing BYE:\n%s\n", bye.String())
	}
	c.ua.Send(bye)

	return nil
}

func (c *Client) doRequestWithAuth(ctx context.Context, req sip.Request) error {
	if c.debug {
		fmt.Printf("[SIP] Outgoing request (%s):\n%s\n", req.Method(), req.String())
	}
	tx, err := c.ua.Request(req)
	if err != nil {
		return err
	}

	res, err := waitFinalResponse(ctx, tx, string(req.Method()), c.debug)
	if err != nil {
		return err
	}

	var response sip.Response
	if res.StatusCode() == 401 || res.StatusCode() == 407 {
		authUri := req.Recipient().String()
		authHeader := c.buildAuthHeader(res, string(req.Method()), authUri)

		newReq := req.Clone().(sip.Request)
		newReq.AppendHeader(authHeader)
		if cseq, ok := newReq.CSeq(); ok {
			cseq.SeqNo++
		}

		if c.debug {
			fmt.Printf("[SIP] Outgoing auth request (%s):\n%s\n", newReq.Method(), newReq.String())
		}

		tx2, err := c.ua.Request(newReq)
		if err != nil {
			return err
		}

		response, err = waitFinalResponse(ctx, tx2, "auth "+string(newReq.Method()), c.debug)
		if err != nil {
			return err
		}
	} else {
		response = res
	}

	if response.StatusCode() == 200 {
		c.updateNAT(response)
		if req.Method() == sip.REGISTER {
			c.updateRegistrationExpires(response)
		}
		return nil
	}
	return fmt.Errorf("request failed: %d %s", response.StatusCode(), response.Reason())
}

// waitFinalResponse waits for a non-provisional (>= 200) SIP response while respecting context cancellation.
func waitFinalResponse(ctx context.Context, tx sip.ClientTransaction, label string, debug bool) (sip.Response, error) {
	resCh := tx.Responses()
	errCh := tx.Errors()
	doneCh := tx.Done()

	for {
		select {
		case res, ok := <-resCh:
			if !ok {
				if errCh != nil {
					select {
					case err, errOk := <-errCh:
						if errOk && err != nil {
							return nil, err
						}
					default:
					}
				}
				return nil, fmt.Errorf("SIP transaction closed without final response (%s)", label)
			}
			if res == nil {
				continue
			}
			if debug {
				fmt.Printf("[SIP] Incoming response (%s): %d %s\n%s\n", label, res.StatusCode(), res.Reason(), res.String())
			}
			if res.StatusCode() < 200 {
				continue
			}
			return res, nil

		case err, ok := <-errCh:
			if !ok {
				errCh = nil
				continue
			}
			if err != nil {
				return nil, err
			}

		case <-doneCh:
			doneCh = nil
			if resCh != nil {
				select {
				case res, ok := <-resCh:
					if ok && res != nil && res.StatusCode() >= 200 {
						if debug {
							fmt.Printf("[SIP] Incoming response (%s): %d %s\n%s\n", label, res.StatusCode(), res.Reason(), res.String())
						}
						return res, nil
					}
				default:
				}
			}
			if errCh != nil {
				select {
				case err, errOk := <-errCh:
					if errOk && err != nil {
						return nil, err
					}
				default:
				}
			}
			return nil, fmt.Errorf("SIP transaction terminated without final response (%s)", label)

		case <-ctx.Done():
			_ = tx.Cancel()
			return nil, ctx.Err()
		}
	}
}

func (c *Client) createBaseRequest(method sip.RequestMethod, fromUri, toUri, recipientUri sip.Uri) sip.Request {
	callIDStr := fmt.Sprintf("%d@%s", time.Now().UnixNano(), getLocalIP())
	if c.publicIP != "" {
		callIDStr = fmt.Sprintf("%d@%s", time.Now().UnixNano(), c.publicIP)
	}
	callID := sip.CallID(callIDStr)

	uaHeader := sip.UserAgentHeader(c.userAgent)
	maxForwards := sip.MaxForwards(70)

	req := sip.NewRequest(
		"",
		method,
		recipientUri,
		"SIP/2.0",
		[]sip.Header{
			(&sip.Address{Uri: fromUri}).AsFromHeader(),
			(&sip.Address{Uri: toUri}).AsToHeader(),
			&sip.ContactHeader{Address: c.getContact()},
			&callID,
			&sip.CSeq{SeqNo: 1, MethodName: method},
			&uaHeader,
			&maxForwards,
		},
		"",
		nil,
	)

	req.SetDestination(fmt.Sprintf("%s:%d", c.outboundProxy, c.port))

	if via, ok := req.Via(); ok && len(via) > 0 {
		via[0].Params.Add("rport", nil)
		via[0].Host = getLocalIP()
		if c.publicIP != "" {
			via[0].Host = c.publicIP
		}
	}

	return req
}

func (c *Client) updateNAT(res sip.Response) {
	if via, ok := res.Via(); ok && len(via) > 0 {
		c.mu.Lock()
		defer c.mu.Unlock()
		if rec, ok := via[0].Params.Get("received"); ok {
			c.publicIP = rec.String()
		}
		if rp, ok := via[0].Params.Get("rport"); ok {
			fmt.Sscanf(rp.String(), "%d", &c.publicPort)
		}
	}
}

func (c *Client) updateRegistrationExpires(res sip.Response) {
	expires, ok := extractResponseExpires(res, c.user)
	c.mu.Lock()
	c.serverExpires = expires
	c.hasServerExpires = ok
	c.mu.Unlock()
}

func (c *Client) serverExpiresString() string {
	c.mu.RLock()
	exp := c.serverExpires
	hasExp := c.hasServerExpires
	c.mu.RUnlock()
	if hasExp {
		return fmt.Sprintf("Expires=%ds", exp)
	}
	return "Expires=none"
}

func extractResponseExpires(res sip.Response, localUser string) (uint32, bool) {
	var fallbackContactExp uint32
	hasFallbackContact := false

	for _, h := range res.GetHeaders("Contact") {
		ch, ok := h.(*sip.ContactHeader)
		if !ok || ch == nil {
			continue
		}
		expVal, found := contactExpires(ch)
		if !found {
			continue
		}
		if ch.Address != nil && ch.Address.User() != nil && ch.Address.User().String() == localUser {
			return expVal, true
		}
		if !hasFallbackContact {
			fallbackContactExp = expVal
			hasFallbackContact = true
		}
	}

	if hasFallbackContact {
		return fallbackContactExp, true
	}

	for _, h := range res.GetHeaders("Expires") {
		if exp, ok := h.(*sip.Expires); ok && exp != nil {
			return uint32(*exp), true
		}
	}

	return 0, false
}

func contactExpires(ch *sip.ContactHeader) (uint32, bool) {
	if ch.Params != nil {
		if val, ok := ch.Params.Get("expires"); ok {
			if parsed, err := strconv.ParseUint(strings.TrimSpace(val.String()), 10, 32); err == nil {
				return uint32(parsed), true
			}
		}
	}
	if ch.Address != nil && ch.Address.UriParams() != nil {
		if val, ok := ch.Address.UriParams().Get("expires"); ok {
			if parsed, err := strconv.ParseUint(strings.TrimSpace(val.String()), 10, 32); err == nil {
				return uint32(parsed), true
			}
		}
	}
	return 0, false
}

func (c *Client) buildAuthHeader(res sip.Response, method, uri string) sip.Header {
	var challenges []sip.Header
	challenges = append(challenges, res.GetHeaders("WWW-Authenticate")...)
	challenges = append(challenges, res.GetHeaders("Proxy-Authenticate")...)

	if len(challenges) == 0 {
		return nil
	}

	challenge := challenges[0].Value()
	parts := parseChallenge(challenge)

	realm := parts["realm"]
	nonce := parts["nonce"]
	opaque, hasOpaque := parts["opaque"]
	qopList := parts["qop"]

	// Digest state management for RFC 2617/7616 compliance
	// Megafon SBC detects duplicate nc values as replay attacks.
	c.authMu.Lock()
	if c.lastNonce != nonce {
		// Server rotated nonce, reset the monotonic counter
		c.lastNonce = nonce
		c.ncCounter = 0
	}
	c.ncCounter++
	nc := fmt.Sprintf("%08x", c.ncCounter)
	c.authMu.Unlock()

	// Unique cnonce per request to satisfy security requirements and Multifon's strict parser
	cnonce := fmt.Sprintf("%016x", time.Now().UnixNano())

	// Multifon typically expects the 11-digit number as the username.
	digestUser := c.user
	if idx := strings.Index(digestUser, "@"); idx != -1 {
		digestUser = digestUser[:idx]
	}

	ha1 := md5Hash(fmt.Sprintf("%s:%s:%s", digestUser, realm, c.password))
	ha2 := md5Hash(fmt.Sprintf("%s:%s", method, uri))

	var authRes string
	var contents string

	useQop := false
	if qopList != "" {
		for _, v := range strings.Split(qopList, ",") {
			if strings.TrimSpace(v) == "auth" {
				useQop = true
				break
			}
		}
	}

	if useQop {
		qop := "auth"
		// Response = MD5(HA1:nonce:nc:cnonce:qop:HA2)
		authRes = md5Hash(fmt.Sprintf("%s:%s:%s:%s:%s:%s", ha1, nonce, nc, cnonce, qop, ha2))
		contents = fmt.Sprintf(`Digest username="%s", realm="%s", nonce="%s", uri="%s", response="%s", qop=%s, nc=%s, cnonce="%s"`, digestUser, realm, nonce, uri, authRes, qop, nc, cnonce)
	} else {
		// Fallback for non-qop path: Response = MD5(HA1:nonce:HA2)
		authRes = md5Hash(fmt.Sprintf("%s:%s:%s", ha1, nonce, ha2))
		contents = fmt.Sprintf(`Digest username="%s", realm="%s", nonce="%s", uri="%s", response="%s"`, digestUser, realm, nonce, uri, authRes)
	}

	if hasOpaque {
		contents = fmt.Sprintf(`%s, opaque="%s"`, contents, opaque)
	}

	return &sip.GenericHeader{
		HeaderName: "Authorization",
		Contents:   contents,
	}
}

func (c *Client) getContact() sip.Uri {
	c.mu.RLock()
	defer c.mu.RUnlock()
	host := getLocalIP()
	if c.publicIP != "" {
		host = c.publicIP
	}
	portVal := sip.Port(5060)
	if c.publicPort != 0 {
		portVal = sip.Port(c.publicPort)
	}

	uri := &sip.SipUri{}
	uri.SetUser(sip.String{Str: c.user})
	uri.SetHost(host)
	uri.SetPort(&portVal)
	return uri
}

func getLocalIP() string {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return "127.0.0.1"
	}
	for _, address := range addrs {
		if ipnet, ok := address.(*net.IPNet); ok && !ipnet.IP.IsLoopback() {
			if ipnet.IP.To4() != nil {
				return ipnet.IP.String()
			}
		}
	}
	return "127.0.0.1"
}

func md5Hash(text string) string {
	h := md5.New()
	io.WriteString(h, text)
	return fmt.Sprintf("%x", h.Sum(nil))
}

func parseChallenge(challenge string) map[string]string {
	result := make(map[string]string)

	idx := strings.Index(challenge, "Digest ")
	if idx != -1 {
		challenge = challenge[idx+7:]
	}

	parts := strings.Split(challenge, ",")
	for _, part := range parts {
		subparts := strings.SplitN(strings.TrimSpace(part), "=", 2)
		if len(subparts) == 2 {
			key := subparts[0]
			val := strings.Trim(subparts[1], `"`)
			result[key] = val
		}
	}
	return result
}
