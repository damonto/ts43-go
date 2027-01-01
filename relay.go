package ts43

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"net/url"
)

const maxEAPRelayRounds = 4

type eapRelayPacket struct {
	Packet string `json:"eap-relay-packet"`
}

type entitlementTransport struct {
	client  *Client
	channel Channel
	profile requestProfile
}

func (t entitlementTransport) callRaw(ctx context.Context, identity Identity, req ServiceEntitlementRequest, op ODSAOperation, additionalApps ...string) ([]byte, []string, error) {
	c := t.client
	httpReq, err := t.profile.buildHTTPRequest(ctx, c.transfer.entitlement, identity, req, op, c.clientTS43(), c.realm(), additionalApps...)
	if err != nil {
		return nil, nil, err
	}
	c.runtime.logger.Debug("TS.43 request", "method", httpReq.Method, "url", httpReq.URL.String(), "auth", req.authMode())
	body, cookies, err := t.send(ctx, httpReq, req.authMode())
	if err != nil {
		return nil, cookieHeaders(cookies), err
	}
	body, cookies, err = t.eapRelay(ctx, identity, body, req, cookies)
	if err != nil {
		return nil, cookieHeaders(cookies), err
	}
	return body, cookieHeaders(cookies), nil
}

func (t entitlementTransport) eapRelay(ctx context.Context, identity Identity, body []byte, req ServiceEntitlementRequest, cookies []*http.Cookie) ([]byte, []*http.Cookie, error) {
	c := t.client
	serverURL, err := url.Parse(c.transfer.entitlement.Server)
	if err != nil {
		return nil, cookies, fmt.Errorf("parse entitlement URL: %w", err)
	}
	jar, err := cookiejar.New(nil)
	if err != nil {
		return nil, cookies, fmt.Errorf("create entitlement cookie jar: %w", err)
	}
	seed := &http.Request{Header: make(http.Header)}
	for _, header := range req.Cookies {
		seed.Header.Add("Cookie", header)
	}
	// Return the complete effective cookie set so callers do not resurrect
	// cookies deleted during authentication or a token-authenticated request.
	jar.SetCookies(serverURL, seed.Cookies())
	jar.SetCookies(serverURL, cookies)
	responseCookies := jar.Cookies(serverURL)
	for attempt := 0; ; attempt++ {
		packet := relayPacket(body)
		if packet == "" {
			return body, responseCookies, nil
		}
		if attempt == maxEAPRelayRounds {
			return nil, responseCookies, errors.New("EAP-AKA relay exhausted")
		}
		var challenge AKAChallenge
		if err := challenge.UnmarshalText([]byte(packet)); err != nil {
			return nil, responseCookies, err
		}
		if t.channel == nil {
			return nil, responseCookies, errors.New("EAP-AKA channel is required")
		}
		current, err := t.channel.Identity(ctx)
		if err != nil {
			return nil, responseCookies, fmt.Errorf("read SIM identity before authentication: %w", err)
		}
		if current == nil || !identity.sameSubscription(*current) {
			return nil, responseCookies, ErrSIMChanged
		}
		akaResp, err := t.channel.AuthenticateAKA(ctx, challenge.AuthenticationRequest())
		if err != nil {
			return nil, responseCookies, err
		}
		eapID, err := IMSIEAPIdentity(mccMNC(identity), identity.IMSI, c.realm())
		if err != nil {
			return nil, responseCookies, err
		}
		responseText, err := RespondToChallengeBase64(&challenge, akaResp, eapID)
		if err != nil {
			return nil, responseCookies, err
		}
		resync := len(akaResp.Auts) != 0
		next, nextCookies, err := t.postRelay(ctx, responseText, req, responseCookies, resync)
		jar.SetCookies(serverURL, nextCookies)
		responseCookies = jar.Cookies(serverURL)
		if err != nil {
			return nil, responseCookies, err
		}
		if resync && relayPacket(next) == "" {
			return nil, responseCookies, errors.New("carrier did not send a new EAP challenge after resynchronization")
		}
		body = next
	}
}

func (t entitlementTransport) postRelay(ctx context.Context, packet string, req ServiceEntitlementRequest, cookies []*http.Cookie, resync bool) ([]byte, []*http.Cookie, error) {
	c := t.client
	data, err := json.Marshal(eapRelayPacket{Packet: packet})
	if err != nil {
		return nil, nil, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.transfer.entitlement.Server, bytes.NewReader(data))
	if err != nil {
		return nil, nil, err
	}
	httpReq.Header.Set("Content-Type", EAPRelayContentType)
	if t.profile == wfcActivationGET {
		httpReq.Header.Set("Accept", WFCResponseAccept)
	} else {
		accept := EAPRelayContentType
		if !resync {
			accept = eapRelayAccept(responseAccept(req))
		}
		httpReq.Header.Set("Accept", accept)
		httpReq.Header.Set("User-Agent", userAgent(req, firstNonEmpty(req.ClientTS43, c.clientTS43())))
	}
	for _, cookie := range cookies {
		httpReq.AddCookie(cookie)
	}
	c.runtime.logger.Debug("TS.43 EAP relay", "method", httpReq.Method, "url", httpReq.URL.String())
	return t.send(ctx, httpReq, req.authMode())
}

func (t entitlementTransport) send(ctx context.Context, req *http.Request, mode requestAuthMode) ([]byte, []*http.Cookie, error) {
	reply, err := doRaw(ctx, t.client.runtime.httpClient, req)
	if err == nil && t.profile == wfcActivationGET {
		err = reply.validateWFCActivation(req.Method, mode)
	}
	return reply.body, reply.cookies, err
}

func relayPacket(data []byte) string {
	var body eapRelayPacket
	if err := json.Unmarshal(data, &body); err != nil {
		return ""
	}
	return body.Packet
}
