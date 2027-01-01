package ts43

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

type ServiceEntitlementRequest struct {
	EntitlementVersion  string
	RequestVersion      string
	AuthenticationToken string
	TemporaryToken      string
	NotificationToken   string
	App                 string
	TerminalID          string
	TerminalVendor      string
	TerminalModel       string
	TerminalSoftware    string
	AppName             string
	AppVersion          string
	ProvisioningVersion string
	Accept              string
	GID1                string
	ClientTS43          string
	OmitEAPID           bool
	Cookies             []string
}

var errAppRequired = errors.New("app is required")

const notificationActionEnableFCM = "2"

type ODSAOperation struct {
	Operation                      Operation
	OperationType                  OperationType
	OperationTargets               []Operation
	TerminalICCID                  string
	TerminalEID                    string
	TargetTerminalID               string
	TargetTerminalICCID            string
	TargetTerminalEID              string
	TargetTerminalModel            string
	TargetTerminalSN               string
	TargetTerminalIMEIs            []string
	TargetTerminalEntitlementProto string
	CompanionTerminalID            string
	CompanionTerminalVendor        string
	CompanionTerminalModel         string
	CompanionTerminalSoftware      string
	CompanionTerminalFriendlyName  string
	CompanionTerminalService       string
	CompanionTerminalICCID         string
	CompanionTerminalEID           string
	OldTerminalID                  string
	OldTerminalICCID               string
	OldTerminalEntitlementProto    string
	MessageResponse                string
	MessageButton                  MessageButton
	MessageButtonSet               bool
}

type requestProfile uint8

const (
	carrierRequest requestProfile = iota
	wfcActivationGET
)

func (profile requestProfile) buildHTTPRequest(ctx context.Context, entitlement Entitlement, identity Identity, req ServiceEntitlementRequest, op ODSAOperation, clientTS43, realm string, additionalApps ...string) (*http.Request, error) {
	if req.App == "" {
		return nil, errAppRequired
	}
	params := make(url.Values)
	if err := addAuthIdentity(params, identity, req, realm); err != nil {
		return nil, err
	}
	if req.NotificationToken != "" {
		params.Set("notif_action", notificationActionEnableFCM)
		params.Set("notif_token", req.NotificationToken)
	}
	if profile == wfcActivationGET {
		setFields(params,
			formField{"terminal_id", req.TerminalID}, formField{"terminal_vendor", "vendorX"},
			formField{"terminal_model", "modelY"}, formField{"terminal_sw_version", "versionZ"},
			formField{"app", AppVoWiFi}, formField{"vers", "0"}, formField{"entitlement_version", defaultWFCEntitlementVersion},
		)
	} else {
		addCommon(params, identity, req, entitlement.UsePost)
	}
	params["app"] = append(params["app"], additionalApps...)
	if op.Operation != "" {
		addOperation(params, op)
	}
	server, err := url.Parse(entitlement.Server)
	if err != nil {
		return nil, fmt.Errorf("parse entitlement server: %w", err)
	}
	var httpReq *http.Request
	if entitlement.UsePost && profile != wfcActivationGET {
		data, err := json.Marshal(jsonBodyFields(params))
		if err != nil {
			return nil, fmt.Errorf("marshal TS.43 request: %w", err)
		}
		httpReq, err = http.NewRequestWithContext(ctx, http.MethodPost, server.String(), bytes.NewReader(data))
		if err != nil {
			return nil, err
		}
		httpReq.Header.Set("Content-Type", "application/json")
	} else {
		query := server.Query()
		for key, values := range params {
			for _, value := range values {
				query.Add(key, value)
			}
		}
		server.RawQuery = query.Encode()
		httpReq, err = http.NewRequestWithContext(ctx, http.MethodGet, server.String(), nil)
		if err != nil {
			return nil, err
		}
	}
	if req.ClientTS43 != "" {
		clientTS43 = req.ClientTS43
	}
	httpReq.Header.Set("Accept", profile.requestAccept(req))
	if profile != wfcActivationGET {
		httpReq.Header.Set("User-Agent", userAgent(req, clientTS43))
	}
	for _, cookie := range req.Cookies {
		if cookie != "" {
			httpReq.Header.Add("Cookie", cookie)
		}
	}
	return httpReq, nil
}

func (profile requestProfile) requestAccept(req ServiceEntitlementRequest) string {
	accept := responseAccept(req)
	if req.authMode() == authEAP {
		if profile == wfcActivationGET {
			return EAPRelayContentType
		}
		return eapRelayAccept(accept)
	}
	return accept
}

func responseAccept(req ServiceEntitlementRequest) string {
	if req.Accept != "" {
		return req.Accept
	}
	if req.App == AppODSAPrimary {
		return ODSAResponseAccept
	}
	return DefaultResponseAccept
}

type requestAuthMode string

const (
	authEAP       requestAuthMode = "eap_aka"
	authCached    requestAuthMode = "token"
	authTemporary requestAuthMode = "temporary_token"
	authOmitted   requestAuthMode = "omitted"
)

func (req ServiceEntitlementRequest) authMode() requestAuthMode {
	switch {
	case req.AuthenticationToken != "":
		return authCached
	case req.TemporaryToken != "":
		return authTemporary
	case req.OmitEAPID:
		return authOmitted
	default:
		return authEAP
	}
}

func eapRelayAccept(accept string) string {
	if accept == "" {
		accept = DefaultResponseAccept
	}
	if acceptHasMediaType(accept, EAPRelayContentType) {
		return accept
	}
	return EAPRelayContentType + ", " + accept
}

func acceptHasMediaType(accept, mediaType string) bool {
	for part := range strings.SplitSeq(accept, ",") {
		value, _, _ := strings.Cut(strings.TrimSpace(part), ";")
		if strings.EqualFold(value, mediaType) {
			return true
		}
	}
	return false
}

func jsonBodyFields(params url.Values) map[string]string {
	body := make(map[string]string, len(params))
	for key, values := range params {
		if key == "app" && len(values) > 1 {
			body[key] = "[" + strings.Join(values, ",") + "]"
			continue
		}
		if key == "target_terminal_imeis" && len(values) > 0 {
			body[key] = values[len(values)-1]
			continue
		}
		body[key] = strings.Join(values, ",")
	}
	return body
}

func addAuthIdentity(params url.Values, identity Identity, req ServiceEntitlementRequest, realm string) error {
	switch req.authMode() {
	case authCached:
		setFields(params,
			formField{"IMSI", identity.IMSI},
			formField{"token", req.AuthenticationToken},
		)
		return nil
	case authTemporary:
		setFields(params, formField{"temporary_token", req.TemporaryToken})
		return nil
	case authOmitted:
		return nil
	}
	eapID, err := IMSIEAPIdentity(mccMNC(identity), identity.IMSI, realm)
	if err != nil {
		return err
	}
	setFields(params, formField{"EAP_ID", eapID})
	return nil
}

func addCommon(params url.Values, identity Identity, req ServiceEntitlementRequest, post bool) {
	version := req.RequestVersion
	if version == "" {
		version = "0"
	}
	setFields(params,
		formField{"terminal_id", req.TerminalID},
		formField{"app", req.App},
		formField{"vers", version},
		formField{"entitlement_version", req.EntitlementVersion},
	)
	setDeviceFields := setFields
	if post {
		setDeviceFields = setOptional
	}
	setDeviceFields(params,
		formField{"terminal_vendor", truncate(req.TerminalVendor, 4)},
		formField{"terminal_model", truncate(req.TerminalModel, 10)},
		formField{"terminal_sw_version", truncate(req.TerminalSoftware, 20)},
	)
	if req.GID1 == "" && versionAtLeast(req.EntitlementVersion, 12) {
		if !post || identity.GID1 != "" {
			params.Set("GID1", identity.GID1)
		}
	}
	setOptional(params,
		formField{"GID1", req.GID1},
		formField{"app_version", req.AppVersion},
		formField{"app_name", req.AppName},
		formField{"provisioning_version", req.ProvisioningVersion},
	)
}

func addOperation(params url.Values, op ODSAOperation) {
	params.Set("operation", op.Operation.String())
	if op.OperationType != OperationTypeOmit {
		params.Set("operation_type", op.OperationType.String())
	}
	setOptional(params,
		formField{"operation_targets", operationTargets(op.OperationTargets)},
		formField{"terminal_iccid", op.TerminalICCID},
		formField{"terminal_eid", op.TerminalEID},
		formField{"target_terminal_id", op.TargetTerminalID},
		formField{"target_terminal_iccid", op.TargetTerminalICCID},
		formField{"target_terminal_eid", op.TargetTerminalEID},
		formField{"target_terminal_model", op.TargetTerminalModel},
		formField{"target_terminal_sn", op.TargetTerminalSN},
		formField{"target_terminal_entitlement_protocol", op.TargetTerminalEntitlementProto},
		formField{"companion_terminal_id", op.CompanionTerminalID},
		formField{"companion_terminal_vendor", op.CompanionTerminalVendor},
		formField{"companion_terminal_model", op.CompanionTerminalModel},
		formField{"companion_terminal_sw_version", op.CompanionTerminalSoftware},
		formField{"companion_terminal_friendly_name", op.CompanionTerminalFriendlyName},
		formField{"companion_terminal_service", op.CompanionTerminalService},
		formField{"companion_terminal_iccid", op.CompanionTerminalICCID},
		formField{"companion_terminal_eid", op.CompanionTerminalEID},
		formField{"old_terminal_id", op.OldTerminalID},
		formField{"old_terminal_iccid", op.OldTerminalICCID},
		formField{"old_terminal_entitlement_protocol", op.OldTerminalEntitlementProto},
		formField{"MSG_response", op.MessageResponse},
	)
	if op.MessageButtonSet {
		params.Set("MSG_btn", op.MessageButton.String())
	}
	setOptionalValues(params, "target_terminal_imeis", op.TargetTerminalIMEIs)
}

type formField struct {
	name  string
	value string
}

func setFields(values url.Values, fields ...formField) {
	for _, field := range fields {
		values.Set(field.name, field.value)
	}
}

func setOptional(values url.Values, fields ...formField) {
	for _, field := range fields {
		if field.value == "" {
			continue
		}
		values.Set(field.name, field.value)
	}
}

func setOptionalValues(values url.Values, name string, fields []string) {
	for _, value := range fields {
		if value == "" {
			continue
		}
		values.Add(name, value)
	}
}

func operationTargets(ops []Operation) string {
	return operationList(ops).String()
}

func userAgent(req ServiceEntitlementRequest, clientTS43 string) string {
	if clientTS43 == "" {
		clientTS43 = DefaultODSAClientTS43
	}
	return fmt.Sprintf("PRD-TS43 term-%s/%s %s/%s OS-Android/%s",
		truncate(req.TerminalVendor, 4),
		truncate(req.TerminalModel, 10),
		clientTS43,
		req.AppVersion,
		truncate(req.TerminalSoftware, 20),
	)
}

func truncate(s string, n int) string {
	if n <= 0 || len(s) <= n {
		return s
	}
	// GMS uses Java String.substring, which counts UTF-16 code units. A
	// surrogate pair cut in half becomes '?' when Android encodes it as UTF-8.
	units := 0
	for i, r := range s {
		size := 1
		if r > 0xffff {
			size = 2
		}
		if units+size > n {
			if units == n {
				return s[:i]
			}
			return s[:i] + "?"
		}
		units += size
	}
	return s
}

func entitlementProtocol(protocol int) string {
	if protocol == 0 {
		return ""
	}
	return strconv.Itoa(protocol)
}

func cookieHeaders(cookies []*http.Cookie) []string {
	headers := make([]string, 0, len(cookies))
	for _, cookie := range cookies {
		if cookie.Name != "" {
			headers = append(headers, cookie.Name+"="+cookie.Value)
		}
	}
	return headers
}
