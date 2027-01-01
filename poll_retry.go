package ts43

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

var errPollingNotTriggered = errors.New("polling not triggered")

type pollingIntervalUnit int

const (
	pollMinutes        pollingIntervalUnit = 0
	pollSeconds        pollingIntervalUnit = 1
	pollTenthsOfSecond pollingIntervalUnit = 2
)

func (c *Client) pollConfiguration(ctx context.Context, offer *transferOffer, credential transferCredential) (*ODSAResponse, error) {
	deadline := c.now().Add(c.transfer.entitlement.PollTimeout)
	ctx, cancel := context.WithTimeout(ctx, c.transfer.entitlement.PollTimeout)
	defer cancel()
	retries := 0
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !c.now().Before(deadline) {
			return nil, fmt.Errorf("acquire configuration timeout: %w", context.DeadlineExceeded)
		}
		resp, err := c.acquireConfiguration(ctx, offer.SourceIdentity, offer.SourceDevice, offer.TargetDevice, credential)
		if credential.rejectedBy(err) && retries < c.transfer.entitlement.AutoRetry511Limit {
			retries++
			nextCredential, refreshErr := c.refreshTransferCredential(ctx, offer)
			if refreshErr != nil {
				return resp, refreshErr
			}
			credential = nextCredential
			continue
		}
		if delay, ok := configurationRetryDelay(c.transfer.entitlement, err); ok {
			if err := c.sleepForPoll(ctx, delay, deadline); err != nil {
				return resp, err
			}
			continue
		}
		if err != nil {
			return resp, err
		}
		credential = c.updateTransferCredential(offer, resp, credential)
		ready, err := c.waitForDownloadConfiguration(ctx, resp, deadline)
		if ready || err != nil {
			return resp, err
		}
	}
}

func (c *Client) pollActivationConfiguration(ctx context.Context, offer *transferOffer, auth activationAuth) (*ODSAResponse, error) {
	deadline := c.now().Add(c.transfer.entitlement.PollTimeout)
	ctx, cancel := context.WithTimeout(ctx, c.transfer.entitlement.PollTimeout)
	defer cancel()
	retries := 0
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !c.now().Before(deadline) {
			return nil, fmt.Errorf("activation configuration timeout: %w", context.DeadlineExceeded)
		}
		resp, err := c.acquireActivationConfigurationOnChannel(ctx, auth.channel, auth.identity, offer.TargetDevice, auth.credential)
		if auth.credential.rejectedBy(err) && retries < c.transfer.entitlement.AutoRetry511Limit {
			retries++
			nextAuth, refreshErr := c.refreshActivationAuth(ctx, offer)
			if refreshErr != nil {
				return resp, refreshErr
			}
			auth = nextAuth
			continue
		}
		if err != nil {
			return resp, err
		}
		auth.credential = c.updateTransferCredential(offer, resp, auth.credential)
		ready, err := c.waitForActivationConfiguration(ctx, resp, deadline)
		if ready || err != nil {
			return resp, err
		}
	}
}

func (c *Client) waitForDownloadConfiguration(ctx context.Context, resp *ODSAResponse, deadline time.Time) (bool, error) {
	switch resp.ServiceStatus {
	case ServiceStatusActivated, ServiceStatusDeactivated:
		if resp.downloadInfoPresent {
			if resp.downloadState() == StateUnknown {
				return false, errDownloadInfoMissing
			}
			return true, nil
		}
	case ServiceStatusActivating:
	case ServiceStatusDeactivatedNoReuse:
		return false, &CarrierDeniedError{Operation: OperationAcquireConf, Result: resp}
	default:
		return false, fmt.Errorf("unexpected download service status %q", resp.ServiceStatus)
	}
	return false, c.waitForPoll(ctx, resp, pollingIntervalUnit(resp.PollingIntervalUnit), deadline)
}

func (c *Client) waitForActivationConfiguration(ctx context.Context, resp *ODSAResponse, deadline time.Time) (bool, error) {
	switch resp.ServiceStatus {
	case ServiceStatusActivated:
		return true, nil
	case ServiceStatusActivating:
		return false, c.waitForPoll(ctx, resp, pollMinutes, deadline)
	case ServiceStatusDeactivated, ServiceStatusDeactivatedNoReuse:
		return false, &CarrierDeniedError{Operation: OperationAcquireConf, Result: resp}
	default:
		return false, fmt.Errorf("unexpected service status %q", resp.ServiceStatus)
	}
}

func (c *Client) pollInterval(resp *ODSAResponse, unit pollingIntervalUnit) (time.Duration, bool) {
	if !resp.PollingIntervalSet {
		interval := c.transfer.entitlement.PollInterval
		return interval, interval > 0
	}
	if resp.PollingInterval <= 0 {
		return 0, false
	}
	scale := time.Minute
	switch unit {
	case pollSeconds:
		scale = time.Second
	case pollTenthsOfSecond:
		scale = 100 * time.Millisecond
	}
	if int64(resp.PollingInterval) > math.MaxInt64/int64(scale) {
		return time.Duration(math.MaxInt64), true
	}
	return time.Duration(resp.PollingInterval) * scale, true
}

func (c *Client) sleepForPoll(ctx context.Context, delay time.Duration, deadline time.Time) error {
	remaining := deadline.Sub(c.now())
	if remaining <= 0 {
		return context.DeadlineExceeded
	}
	return c.sleep(ctx, min(delay, remaining))
}

func (c *Client) waitForPoll(ctx context.Context, resp *ODSAResponse, unit pollingIntervalUnit, deadline time.Time) error {
	interval, ok := c.pollInterval(resp, unit)
	if !ok {
		return errPollingNotTriggered
	}
	return c.sleepForPoll(ctx, interval, deadline)
}

func configurationRetryDelay(entitlement Entitlement, err error) (time.Duration, bool) {
	httpErr, ok := errors.AsType[*HTTPError](err)
	if !entitlement.SupportRetryAfter || !ok || httpErr.StatusCode != http.StatusServiceUnavailable {
		return 0, false
	}
	if entitlement.UseServerRetryAfterDelay {
		// Pixel interprets Retry-After as seconds. HTTP dates and malformed
		// values fall back to the carrier interval, without refreshing tokens.
		seconds, err := strconv.ParseInt(strings.TrimSpace(httpErr.Header.Get("Retry-After")), 10, 64)
		const maxRetryAfterSeconds = math.MaxInt64 / int64(time.Second)
		if err == nil && seconds >= 0 && seconds <= maxRetryAfterSeconds {
			return time.Duration(seconds) * time.Second, true
		}
	}
	interval := entitlement.PollInterval
	return interval, interval > 0
}
