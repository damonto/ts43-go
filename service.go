package ts43

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"
)

var (
	errDownloadInfoMissing = errors.New("download info is missing")
	// ErrTransferBusy means another call is already continuing this transfer.
	ErrTransferBusy = errors.New("transfer continuation is in progress")
	// ErrSMDPTransferRequiresLPA reports that transfer type 8 cannot be
	// completed through TS.43 alone.
	ErrSMDPTransferRequiresLPA = errors.New("SMDP reusable activation code transfer requires LPA metadata lookup and source profile deletion")
)

const sourceProfileDeletedEntitlementProtocol = 1

func (c *Client) Transfer(ctx context.Context) (*Result, error) {
	if c.transfer.source.Channel == nil {
		return nil, errors.New("source channel is required")
	}
	current, err := c.transfer.source.Channel.Identity(ctx)
	if err != nil {
		return nil, fmt.Errorf("read source SIM identity: %w", err)
	}
	if current == nil {
		return nil, errors.New("source SIM identity is missing")
	}
	identity := *current
	source := c.transfer.source.Device
	if source.ICCID != "" && identity.ICCID != "" && source.ICCID != identity.ICCID {
		return nil, ErrSIMChanged
	}
	source.ICCID = firstNonEmpty(identity.ICCID, source.ICCID)
	c, err = c.forIdentity(identity)
	if err != nil {
		return nil, err
	}
	if c.transfer.entitlement.TransferType == TransferTypeReusableActivationCodeSMDP {
		return nil, ErrSMDPTransferRequiresLPA
	}
	target := c.transfer.target.Device
	tokens, err := c.fetchTransferToken(ctx, identity, source, target)
	if err != nil {
		return nil, err
	}
	offer := &transferOffer{
		SourceIdentity: identity,
		SourceDevice:   source,
		TargetDevice:   target,
		AuthToken:      tokens.Auth,
		TemporaryToken: tokens.Temporary,
	}
	return c.activate(ctx, offer, UserInputResult{Button: MessageButtonUnknown})
}

func (c *Client) forIdentity(identity Identity) (*Client, error) {
	if c.transfer.entitlement.Server != "" {
		return c, nil
	}
	requested := c.transfer.entitlement
	discovered, err := c.transfer.entitlements.Discover(identity, requested.SourceSIMType)
	if err != nil {
		return nil, err
	}
	discovered.SourceSIMType = requested.SourceSIMType
	discovered.DisableMultiIMEISharing = requested.DisableMultiIMEISharing
	if c.runtime.explicitTimeout || discovered.Timeout == 0 {
		discovered.Timeout = requested.Timeout
	}
	if c.runtime.explicitRetryLimit {
		discovered.AutoRetry511Limit = requested.AutoRetry511Limit
		discovered.AutoRetry511LimitSet = requested.AutoRetry511LimitSet
	}
	if discovered.PollInterval <= 0 {
		discovered.PollInterval = requested.PollInterval
	}
	if discovered.PollTimeout <= 0 {
		discovered.PollTimeout = requested.PollTimeout
	}
	resolved := *c
	resolved.transfer.entitlement = discovered
	if c.runtime.defaultTransport != nil {
		resolved.runtime.httpClient = &http.Client{
			Transport: c.runtime.defaultTransport,
			Timeout:   discovered.Timeout,
		}
	}
	return &resolved, nil
}

func (c *Client) Continue(ctx context.Context, result *Result, req ContinueRequest) (*Result, error) {
	session, err := result.lockSession(ctx)
	if err != nil {
		return result, err
	}
	defer session.mu.Unlock()
	if session.client != nil {
		c = session.client
	}
	if result.State == StateDone || result.State == StateDismissed {
		return result, nil
	}
	if req.Websheet != nil && session.websheetOpen {
		return c.handleWebsheetResult(ctx, result, *req.Websheet)
	}
	switch result.State {
	case StatePendingUserInput:
		if req.UserInput == nil {
			return result, errors.New("user input is required")
		}
		if req.UserInput.Button == MessageButtonUnknown {
			return result, errors.New("user input button is required")
		}
		next, err := c.submitTransfer(ctx, result, *req.UserInput)
		var denied *CarrierDeniedError
		if errors.As(err, &denied) && denied.Operation == OperationManage && denied.Result != nil && denied.Result.OperationResult == OperationResultInvalidMessageResponse {
			result.ManageSubscription = denied.Result
			if denied.Result.Message.Text != "" {
				result.setState(StatePendingUserInput, UserInputEvent{Message: denied.Result.Message})
			}
			c.emit(result.Event)
			return result, nil
		}
		return next, err
	case StatePendingWebsheet:
		if req.Websheet == nil {
			return result, errors.New("websheet result is required")
		}
		return c.handleWebsheetResult(ctx, result, *req.Websheet)
	case StatePendingConfiguration:
		return c.continueConfiguration(ctx, result)
	case StatePendingActivation:
		return c.resumeActivation(ctx, result)
	case StatePendingSourceProfileDeletion:
		if !req.SourceProfileDeleted {
			return result, errors.New("source profile deletion confirmation is required")
		}
		if IsSourceCredentialTransferType(c.transfer.entitlement.TransferType) {
			if session.offer.SourceDevice.EntitlementProtocol == 0 {
				session.offer.SourceDevice.EntitlementProtocol = sourceProfileDeletedEntitlementProtocol
			}
			return c.continueConfiguration(ctx, result)
		}
		if c.transfer.entitlement.TransferType != TransferTypeTemporaryTokenVariant11 {
			return c.continueConfiguration(ctx, result)
		}
		return c.submitTransfer(ctx, result, UserInputResult{Button: MessageButtonUnknown})
	default:
		return result, fmt.Errorf("state %d cannot continue", result.State)
	}
}

// CompleteActivation records installation after a requested download and completes
// any remaining carrier activation. It can also resume pending activation. Retain
// the returned result alongside an error to resume this phase.
func (c *Client) CompleteActivation(ctx context.Context, result *Result, activation ActivationResult) (*Result, error) {
	session, err := result.lockSession(ctx)
	if err != nil {
		return result, err
	}
	defer session.mu.Unlock()
	if session.client != nil {
		c = session.client
	}
	switch result.State {
	case StateDone, StateDismissed:
		return result, nil
	case StatePendingDownload, StatePendingSMDSDiscovery:
		// The caller owns installation for these download events.
	case StatePendingActivation:
		return c.resumeActivation(ctx, result)
	case StatePendingConfiguration:
		return result, errors.New("download configuration is still pending")
	default:
		return result, fmt.Errorf("state %d cannot complete activation", result.State)
	}
	session.profileInstalled = true
	offer := session.offer
	offer.installedICCID = activation.ICCID
	if iccid := firstNonEmpty(activation.ICCID, result.DownloadConfig.ProfileICCID); iccid != "" {
		offer.TargetDevice.ICCID = iccid
		result.DownloadConfig.ProfileICCID = iccid
	}
	return c.resumeActivation(ctx, result)
}

// reportActivation submits the post-installation update.
func (c *Client) reportActivation(ctx context.Context, result *Result, offer *transferOffer) error {
	auth, err := c.activationAuth(ctx, offer)
	if err != nil {
		return err
	}
	for attempt := 0; ; attempt++ {
		update, err := c.updateSubscriptionOnChannel(ctx, auth.channel, auth.identity, offer.SourceDevice, offer.TargetDevice, auth.credential)
		result.UpdateSubscription = update
		if !auth.credential.rejectedBy(err) || attempt >= c.transfer.entitlement.AutoRetry511Limit {
			if err != nil {
				return err
			}
			result.session.updateAccepted = true
			c.updateTransferCredential(offer, update, auth.credential)
			return nil
		}
		auth, err = c.refreshActivationAuth(ctx, offer)
		if err != nil {
			return err
		}
		result.DownloadConfig.ProfileICCID = offer.TargetDevice.ICCID
	}
}

func (c *Client) resumeActivation(ctx context.Context, result *Result) (*Result, error) {
	session := result.session
	if session.profileInstalled && session.downloadActivated {
		// GMS marks direct downloads and ServiceStatus=1 as already activated.
		// Installation still has to finish, but no activation request is needed.
		result.setState(StateDone, DoneEvent{})
		c.emit(result.Event)
		return result, nil
	}
	offer := session.offer
	// Installation is complete even if authentication or reporting fails.
	// Retrying this phase must never offer another download.
	result.setState(StatePendingActivation, ActivationPendingEvent{ICCID: offer.TargetDevice.ICCID})
	if !session.updateAccepted {
		if err := c.reportActivation(ctx, result, offer); err != nil {
			return result, err
		}
	}
	result.setState(StatePendingActivation, ActivationPendingEvent{ICCID: offer.TargetDevice.ICCID, SubscriptionResult: SubscriptionResultDone})
	auth, err := c.activationAuth(ctx, offer)
	if err != nil {
		return result, err
	}
	configuration, err := c.pollActivationConfiguration(ctx, offer, auth)
	result.DownloadConfig.ProfileICCID = offer.TargetDevice.ICCID
	result.UpdateConfiguration = configuration
	if errors.Is(err, errPollingNotTriggered) {
		c.emit(result.Event)
		return result, nil
	}
	if err != nil {
		return result, err
	}
	result.setState(StateDone, DoneEvent{})
	c.emit(result.Event)
	return result, nil
}

func (c *Client) fetchTransferToken(ctx context.Context, identity Identity, source, target Device) (TransferTokenResult, error) {
	return c.fetchTransferTokenWithChannel(ctx, c.transfer.source.Channel, identity, source, target)
}

func (c *Client) fetchTransferTokenWithChannel(ctx context.Context, channel Channel, identity Identity, source, target Device) (TransferTokenResult, error) {
	for attempt := 0; ; attempt++ {
		tokens, err := c.fetchTransferTokenOnce(ctx, channel, identity, source, target)
		if isHTTPStatus(err, http.StatusNetworkAuthenticationRequired) && attempt < c.transfer.entitlement.AutoRetry511Limit {
			continue
		}
		if err != nil {
			return TransferTokenResult{}, err
		}
		return tokens, nil
	}
}

func (c *Client) fetchTransferTokenOnce(ctx context.Context, channel Channel, identity Identity, source, target Device) (TransferTokenResult, error) {
	auth, err := c.authenticate(ctx, channel, identity, source)
	if err != nil {
		return TransferTokenResult{}, err
	}
	auth, err = c.checkEligibility(ctx, channel, identity, source, target, auth)
	if err != nil {
		return TransferTokenResult{}, err
	}
	return c.transferTokens(ctx, channel, identity, source, auth)
}

func (c *Client) activate(ctx context.Context, offer *transferOffer, answer UserInputResult) (*Result, error) {
	result := &Result{session: &transferSession{client: c, offer: offer}}
	return c.submitTransfer(ctx, result, answer)
}

func (c *Client) submitTransfer(ctx context.Context, result *Result, answer UserInputResult) (*Result, error) {
	offer := result.session.offer
	credential, err := c.transferCredential(ctx, offer)
	if err != nil {
		return result, err
	}
	var manage *ODSAResponse
	for manageAttempt := 0; ; manageAttempt++ {
		manage, err = c.manageSubscription(ctx, offer.SourceIdentity, offer.SourceDevice, offer.TargetDevice, credential, answer)
		result.ManageSubscription = manage
		if credential.rejectedBy(err) && manageAttempt < c.transfer.entitlement.AutoRetry511Limit {
			nextCredential, refreshErr := c.refreshTransferCredential(ctx, offer)
			if refreshErr != nil {
				return result, refreshErr
			}
			credential = nextCredential
			continue
		}
		break
	}
	if manage != nil {
		// A carrier can rotate credentials even when it rejects user input.
		c.updateTransferCredential(offer, manage, credential)
	}
	if err != nil {
		return result, err
	}
	switch manage.SubscriptionResult {
	case SubscriptionResultDeleteProfileInUse:
		result.session.sourceProfileICCID = firstNonEmpty(offer.SourceDevice.ICCID, offer.SourceIdentity.ICCID)
		result.setState(StatePendingSourceProfileDeletion, SourceProfileDeletionEvent{ICCID: result.session.sourceProfileICCID})
	case SubscriptionResultRequiresUserInput:
		result.setState(StatePendingUserInput, UserInputEvent{Message: manage.Message})
	case SubscriptionResultContinueToWebsheet:
		return c.openWebsheet(result, manage.Websheet, ServiceStatusUnknown)
	case SubscriptionResultDownloadProfile:
		return c.applyDownloadResponse(result, manage, ServiceStatusActivated)
	case SubscriptionResultDismiss:
		result.setState(StateDismissed, DismissEvent{SubscriptionResult: manage.SubscriptionResult})
	case SubscriptionResultDelayedDownload:
		if !c.transfer.entitlement.UseSMDSDelayedDownload {
			return c.continueConfiguration(ctx, result)
		}
		result.setState(StatePendingSMDSDiscovery, smdsDiscoveryEvent(offer, manage.SubscriptionResult))
	default:
		return result, &CarrierDeniedError{Operation: OperationManage, Result: manage}
	}
	c.emit(result.Event)
	return result, nil
}

func (c *Client) continueConfiguration(ctx context.Context, result *Result) (*Result, error) {
	offer := result.session.offer
	result.setState(StatePendingConfiguration, ConfigurationPendingEvent{ICCID: offer.TargetDevice.ICCID})
	credential, err := c.transferCredential(ctx, offer)
	if err != nil {
		return result, err
	}
	configuration, err := c.pollConfiguration(ctx, offer, credential)
	result.Configuration = configuration
	if errors.Is(err, errPollingNotTriggered) {
		c.emit(result.Event)
		return result, nil
	}
	if err != nil {
		return result, err
	}
	return c.applyDownloadResponse(result, configuration, configuration.ServiceStatus)
}

func (c *Client) refreshTransferCredential(ctx context.Context, offer *transferOffer) (transferCredential, error) {
	// A temporary token can expire while the source authentication token is
	// still usable, including after the source subscription stops authenticating.
	if c.usesTemporaryToken() && authCredential(offer.AuthToken).validAt(c.now()) {
		tokens, err := c.acquireTemporaryToken(ctx, c.transfer.source.Channel, offer.SourceIdentity, offer.SourceDevice, offer.AuthToken)
		if err == nil {
			offer.AuthToken = tokens.Auth
			offer.TemporaryToken = tokens.Temporary
			return temporaryCredential(tokens.Temporary), nil
		}
		if !isHTTPStatus(err, http.StatusNetworkAuthenticationRequired) || c.transfer.entitlement.AutoRetry511Limit <= 0 {
			return transferCredential{}, err
		}
	}
	tokens, err := c.fetchTransferToken(ctx, offer.SourceIdentity, offer.SourceDevice, offer.TargetDevice)
	if err != nil {
		return transferCredential{}, err
	}
	offer.AuthToken = tokens.Auth
	offer.TemporaryToken = tokens.Temporary
	return c.transferCredentialFromTokens(tokens), nil
}

type activationAuth struct {
	identity   Identity
	channel    Channel
	credential transferCredential
}

func (c *Client) activationAuth(ctx context.Context, offer *transferOffer) (activationAuth, error) {
	auth := activationAuth{identity: offer.SourceIdentity, channel: c.transfer.source.Channel, credential: c.offerCredential(offer)}
	if !auth.credential.validAt(c.now()) {
		return c.refreshActivationAuth(ctx, offer)
	}
	if offer.activationIdentity != nil {
		auth.identity = *offer.activationIdentity
		auth.channel = c.transfer.target.Channel
	}
	return auth, nil
}

func (c *Client) refreshActivationAuth(ctx context.Context, offer *transferOffer) (activationAuth, error) {
	if c.usesTemporaryToken() {
		offer.TemporaryToken = TemporaryToken{}
	} else {
		offer.AuthToken = AuthToken{}
	}
	channel := c.transfer.target.Channel
	if channel == nil {
		return activationAuth{}, errors.New("target channel is required to refresh activation credential")
	}
	current, err := channel.Identity(ctx)
	if err != nil {
		return activationAuth{}, fmt.Errorf("read target subscription identity: %w", err)
	}
	if current == nil {
		return activationAuth{}, errors.New("target subscription identity is missing")
	}
	identity := *current
	if offer.installedICCID != "" && identity.ICCID != "" && identity.ICCID != offer.installedICCID {
		return activationAuth{}, ErrSIMChanged
	}
	if offer.activationIdentity != nil && !offer.activationIdentity.sameSubscription(identity) {
		return activationAuth{}, ErrSIMChanged
	}
	target := offer.TargetDevice
	target.ICCID = firstNonEmpty(identity.ICCID, target.ICCID)
	offer.TargetDevice.ICCID = target.ICCID
	tokens, err := c.fetchTransferTokenWithChannel(ctx, channel, identity, target, target)
	if err != nil {
		return activationAuth{}, fmt.Errorf("refresh activation credential: %w", err)
	}
	offer.AuthToken = tokens.Auth
	offer.TemporaryToken = tokens.Temporary
	offer.activationIdentity = &identity
	return activationAuth{identity: identity, channel: channel, credential: c.transferCredentialFromTokens(tokens)}, nil
}

func (c *Client) transferTokens(ctx context.Context, channel Channel, identity Identity, source Device, auth AuthToken) (TransferTokenResult, error) {
	if !c.usesTemporaryToken() {
		return TransferTokenResult{Auth: auth}, nil
	}
	return c.acquireTemporaryToken(ctx, channel, identity, source, auth)
}

func (c *Client) transferCredential(ctx context.Context, offer *transferOffer) (transferCredential, error) {
	credential := c.offerCredential(offer)
	if credential.validAt(c.now()) {
		return credential, nil
	}
	return c.refreshTransferCredential(ctx, offer)
}

func (c *Client) transferCredentialFromTokens(tokens TransferTokenResult) transferCredential {
	if c.usesTemporaryToken() {
		return temporaryCredential(tokens.Temporary)
	}
	return authCredential(tokens.Auth)
}

func (c *Client) updateTransferCredential(offer *transferOffer, resp *ODSAResponse, credential transferCredential) transferCredential {
	if credential.temporaryToken {
		offer.AuthToken = authTokenFromResponse(offer.AuthToken, resp, resp.cookies, c.now())
		next := credential.temporary
		next.Cookies = resp.cookies
		offer.TemporaryToken = next
		return temporaryCredential(next)
	}
	next := authTokenFromResponse(credential.auth, resp, resp.cookies, c.now())
	offer.AuthToken = next
	return authCredential(next)
}

func (resp *ODSAResponse) downloadState() State {
	switch {
	case resp.Download.ActivationCode != "", resp.Download.SMDPFQDN != "" && resp.Download.ProfileICCID != "":
		return StatePendingDownload
	case resp.DownloadWebsheet.URL != "":
		return StatePendingWebsheet
	default:
		return StateUnknown
	}
}

func (c *Client) openWebsheet(result *Result, sheet Websheet, status ServiceStatus) (*Result, error) {
	result.session.websheetOpen = true
	result.session.websheetDownloadStatus = status
	result.setState(StatePendingWebsheet, WebsheetEvent{Websheet: sheet})
	c.emit(result.Event)
	return result, nil
}

func (c *Client) applyDownloadResponse(result *Result, resp *ODSAResponse, status ServiceStatus) (*Result, error) {
	switch resp.downloadState() {
	case StatePendingDownload:
		return c.applyDownloadConfiguration(result, resp.Download, status)
	case StatePendingWebsheet:
		return c.openWebsheet(result, resp.DownloadWebsheet, status)
	default:
		return result, errDownloadInfoMissing
	}
}

func smdsDiscoveryEvent(offer *transferOffer, subscriptionResult SubscriptionResult) SMDSDiscoveryEvent {
	return SMDSDiscoveryEvent{
		SourceICCID:        firstNonEmpty(offer.SourceDevice.ICCID, offer.SourceIdentity.ICCID),
		TargetEID:          offer.TargetDevice.EID,
		TargetIMEI:         offer.TargetDevice.IMEI,
		SubscriptionResult: subscriptionResult,
	}
}

func (c *Client) applyDownloadConfiguration(result *Result, cfg DownloadConfig, status ServiceStatus) (*Result, error) {
	session := result.session
	cfg.IMEI = firstNonEmpty(cfg.IMEI, session.offer.TargetDevice.IMEI)
	if cfg.ActivationCode == "" && cfg.SMDPFQDN == "" {
		return result, errDownloadInfoMissing
	}
	session.downloadActivated = status == ServiceStatusActivated
	result.DownloadConfig = cfg
	result.setState(StatePendingDownload, DownloadReadyEvent{Config: result.DownloadConfig})
	c.emit(result.Event)
	return result, nil
}

func (r *Result) setState(state State, event Event) {
	r.session.state, r.session.event = state, event
	r.State, r.Event = state, event
}

func (r *Result) lockSession(ctx context.Context) (*transferSession, error) {
	if r == nil || r.session == nil || r.session.offer == nil {
		return nil, errors.New("transfer session is required")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	session := r.session
	if !session.mu.TryLock() {
		return nil, ErrTransferBusy
	}
	r.State, r.Event = session.state, session.event
	return session, nil
}

func (c *Client) now() time.Time {
	if c.runtime.now != nil {
		return c.runtime.now()
	}
	return time.Now()
}

func (c *Client) sleep(ctx context.Context, d time.Duration) error {
	if c.runtime.sleep != nil {
		return c.runtime.sleep(ctx, d)
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (c *Client) emit(event Event) {
	if c.runtime.events == nil {
		return
	}
	select {
	case c.runtime.events <- event:
	default:
	}
}

func (c *Client) offerCredential(offer *transferOffer) transferCredential {
	if c.usesTemporaryToken() {
		return temporaryCredential(offer.TemporaryToken)
	}
	return authCredential(offer.AuthToken)
}
