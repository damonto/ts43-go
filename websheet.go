package ts43

import (
	"context"
	"errors"
	"fmt"
)

// ErrWebsheetDismissed reports that the carrier websheet dismissed the flow.
var ErrWebsheetDismissed = errors.New("websheet dismissed")

func (c *Client) handleWebsheetResult(ctx context.Context, result *Result, callback WebsheetResult) (*Result, error) {
	session := result.session
	offer := session.offer
	switch callback.Event {
	case WebsheetEventProfileReadyWithActivationCode:
		if session.profileInstalled || result.State == StatePendingDownload {
			return result, nil
		}
		if callback.ActivationCode == "" {
			return result, errors.New("activation code is required")
		}
		return c.applyDownloadConfiguration(result, DownloadConfig{
			ActivationCode: callback.ActivationCode,
			ProfileICCID:   callback.ICCID,
			IMEI:           callback.IMEI,
		}, session.websheetDownloadStatus)
	case WebsheetEventProfileReadyWithDefaultSMDP:
		if session.profileInstalled || result.State == StatePendingDownload {
			return result, nil
		}
		if callback.SMDPFQDN == "" {
			return result, errors.New("default SM-DP+ is required")
		}
		iccid := callback.ICCID
		if iccid == "0" {
			iccid = ""
		}
		return c.applyDownloadConfiguration(result, DownloadConfig{
			SMDPFQDN:     callback.SMDPFQDN,
			ProfileICCID: iccid,
			IMEI:         callback.IMEI,
		}, session.websheetDownloadStatus)
	case WebsheetEventSelectionCompleted:
		if session.profileInstalled {
			return result, nil
		}
		if callback.ICCID == "" && callback.IMEI == "" {
			return result, errors.New("selected ICCID or IMEI is required")
		}
		session.websheetOpen = false
		if callback.ICCID != "" {
			offer.SourceDevice.ICCID = callback.ICCID
			offer.SourceIdentity.ICCID = callback.ICCID
		}
		if callback.IMEI != "" {
			offer.SourceDevice.IMEI = callback.IMEI
		}
		return c.submitTransfer(ctx, result, UserInputResult{Button: MessageButtonUnknown})
	case WebsheetEventDismissFlow:
		session.websheetOpen = false
		if !session.profileInstalled {
			result.setState(StateDismissed, DismissEvent{SubscriptionResult: SubscriptionResultDismiss})
			c.emit(result.Event)
		}
		return result, ErrWebsheetDismissed
	case WebsheetEventFinishFlow:
		session.websheetOpen = false
		return c.continueWebsheetNextAction(ctx, result, callback.NextAction)
	case WebsheetEventDeleteToken:
		offer.AuthToken = AuthToken{}
		offer.TemporaryToken = TemporaryToken{}
		return result, nil
	case WebsheetEventCheckProfileServiceStatus:
		if session.profileInstalled {
			return c.resumeActivation(ctx, result)
		}
		return c.continueConfiguration(ctx, result)
	case WebsheetEventDeleteProfileInUse:
		if session.profileInstalled {
			return result, nil
		}
		session.sourceProfileICCID = firstNonEmpty(callback.ICCID, session.sourceProfileICCID, offer.SourceDevice.ICCID, offer.SourceIdentity.ICCID)
		result.setState(StatePendingSourceProfileDeletion, SourceProfileDeletionEvent{ICCID: session.sourceProfileICCID})
		c.emit(result.Event)
		return result, nil
	default:
		return result, errors.New("websheet callback event is required")
	}
}

func (c *Client) continueWebsheetNextAction(ctx context.Context, result *Result, next Operation) (*Result, error) {
	session := result.session
	if next == "" {
		next = OperationAcquireConf
	}
	if session.profileInstalled && (next == OperationAcquireConf || next == OperationManage) {
		// Continue activation reporting or confirmation after installation;
		// a portal callback must never request another transfer or download.
		return c.resumeActivation(ctx, result)
	}
	switch next {
	case OperationAcquireConf:
		return c.continueConfiguration(ctx, result)
	case OperationManage:
		return c.submitTransfer(ctx, result, UserInputResult{Button: MessageButtonUnknown})
	default:
		return result, fmt.Errorf("unsupported websheet next action %q", next)
	}
}
