package ts43

import (
	"errors"
	"fmt"
	"time"
)

var (
	// ErrEntitlementNotFound reports that no supplied carrier entitlement
	// record matches the source SIM identity.
	ErrEntitlementNotFound = errors.New("entitlement config not found")

	// ErrEntitlementAmbiguous reports that discovery matched multiple carrier
	// records and cannot safely choose one.
	ErrEntitlementAmbiguous = errors.New("entitlement config is ambiguous")

	// ErrEntitlementUnsupported reports that the matched carrier does not
	// support the requested pSIM/eSIM transfer direction.
	ErrEntitlementUnsupported = errors.New("entitlement transfer is unsupported")
)

type entitlementRecord struct {
	MCCMNC                                     string  `json:"mccmnc"`
	PreferredAPN                               *string `json:"preferredApn"`
	GID1                                       *string `json:"gid1"`
	GID2                                       *string `json:"gid2"`
	SPN                                        *string `json:"spn"`
	IMSIPrefixXPattern                         *string `json:"imsiPrefixXpattern"`
	CarrierName                                string  `json:"carrierName"`
	EntitlementServer                          string  `json:"entitlementServer"`
	App                                        string  `json:"app"`
	AppName                                    *string `json:"appName"`
	EntitlementVersion                         string  `json:"entitlementVersion"`
	ProvisioningVersion                        string  `json:"provisioningVersion"`
	RequestVersion                             string  `json:"requestVersion"`
	TimeoutSeconds                             int     `json:"timeoutSeconds"`
	TransferTypePsim                           int     `json:"transferTypePsim"`
	TransferTypeEsim                           int     `json:"transferTypeEsim"`
	AcquireConfigurationPollingIntervalMinutes int     `json:"acquireConfigurationPollingIntervalMinutes"`
	AcquireConfigurationPollingTimeoutMinutes  int     `json:"acquireConfigurationPollingTimeoutMinutes"`
	UseHTTPPost                                bool    `json:"useHttpPost"`
	AutoRetry511Limit                          *int    `json:"autoRetry511Limit"`
	SupportPsimToEsimTransfer                  bool    `json:"supportPsimToEsimTransfer"`
	SupportEsimToEsimTransfer                  bool    `json:"supportEsimToEsimTransfer"`
	UseSMDSDelayedDownload                     bool    `json:"useSmdsDelayedDownload"`
	UseTempTokenConversion                     bool    `json:"useTempTokenConversion"`
	SetTargetTerminalFields                    bool    `json:"setTargetTerminalFields"`
	SetCheckEligibilityTargetTerminalID        bool    `json:"setCheckEligibilityTargetTerminalId"`
	SupportRetryAfter                          bool    `json:"supportRetryAfter"`
	UseServerRetryAfterDelay                   *bool   `json:"useServerRetryAfterDelay,omitempty"`
	EnableDelayedESIMPushNotification          bool    `json:"enableDelayedEsimPushNotification"`
	SupportsMultipleTransfer                   bool    `json:"supportsMultipleTransfer"`
	RestrictOldTerminalFields                  bool    `json:"restrictOldTerminalFields"`
}

// Discover returns the Google transfer entitlement configuration for the source
// SIM identity in the application-supplied carrier configuration.
func (c *EntitlementConfigs) Discover(identity Identity, sourceSIMType SIMType) (Entitlement, error) {
	if identity.MCC == "" || identity.MNC == "" {
		return Entitlement{}, errors.New("source MCC/MNC is required")
	}
	var records []entitlementRecord
	if c != nil {
		records = c.records
	}
	record, err := selectEntitlementRecord(records, identity, sourceSIMType)
	if err != nil {
		return Entitlement{}, err
	}
	return record.entitlement(sourceSIMType)
}

func selectEntitlementRecord(records []entitlementRecord, identity Identity, sourceSIMType SIMType) (entitlementRecord, error) {
	matches := bestCarrierMatches(records, func(record entitlementRecord) (int, bool) {
		return record.match().googleScore(identity)
	})
	if len(matches) == 0 {
		return entitlementRecord{}, fmt.Errorf("%w for MCCMNC %s", ErrEntitlementNotFound, mccMNC(identity))
	}
	first := matches[0]
	config, err := first.entitlement(sourceSIMType)
	for _, candidate := range matches[1:] {
		other, otherErr := candidate.entitlement(sourceSIMType)
		if candidate.CarrierName != first.CarrierName || candidate.EntitlementServer != first.EntitlementServer ||
			other != config || (otherErr == nil) != (err == nil) {
			return entitlementRecord{}, fmt.Errorf("%w for MCCMNC %s", ErrEntitlementAmbiguous, mccMNC(identity))
		}
	}
	return first, nil
}

func (r entitlementRecord) match() carrierMatch {
	return carrierMatch{
		MCCMNC:             r.MCCMNC,
		PreferredAPN:       r.PreferredAPN,
		GID1:               r.GID1,
		GID2:               r.GID2,
		SPN:                r.SPN,
		IMSIPrefixXPattern: r.IMSIPrefixXPattern,
	}
}

func (r entitlementRecord) entitlement(sourceSIMType SIMType) (Entitlement, error) {
	switch sourceSIMType {
	case SIMTypeESIM:
		if !r.SupportEsimToEsimTransfer {
			return Entitlement{}, fmt.Errorf("%w for MCCMNC %s eSIM source", ErrEntitlementUnsupported, r.MCCMNC)
		}
		return r.toEntitlement(sourceSIMType, TransferType(r.TransferTypeEsim)), nil
	case SIMTypePSIM:
		if !r.SupportPsimToEsimTransfer {
			return Entitlement{}, fmt.Errorf("%w for MCCMNC %s pSIM source", ErrEntitlementUnsupported, r.MCCMNC)
		}
		return r.toEntitlement(sourceSIMType, TransferType(r.TransferTypePsim)), nil
	default:
		return Entitlement{}, errors.New("source SIM type is invalid")
	}
}

func (r entitlementRecord) toEntitlement(sourceSIMType SIMType, transferType TransferType) Entitlement {
	entitlement := Entitlement{
		Server:                              r.EntitlementServer,
		UsePost:                             r.UseHTTPPost,
		SourceSIMType:                       sourceSIMType,
		TransferType:                        transferType,
		UseTempTokenConversion:              r.UseTempTokenConversion,
		SetTargetTerminalFields:             r.SetTargetTerminalFields,
		SetCheckEligibilityTargetTerminalID: r.SetCheckEligibilityTargetTerminalID,
		SupportRetryAfter:                   r.SupportRetryAfter,
		UseServerRetryAfterDelay:            true,
		EnableDelayedESIMPushNotification:   r.EnableDelayedESIMPushNotification,
		SupportsMultipleTransfer:            r.SupportsMultipleTransfer,
		RestrictOldTerminalFields:           r.RestrictOldTerminalFields,
		UseSMDSDelayedDownload:              r.UseSMDSDelayedDownload,
		PollInterval:                        time.Duration(r.AcquireConfigurationPollingIntervalMinutes) * time.Minute,
		PollTimeout:                         time.Duration(r.AcquireConfigurationPollingTimeoutMinutes) * time.Minute,
		App:                                 r.App,

		ProvisioningVersion: r.ProvisioningVersion,
		RequestVersion:      r.RequestVersion,
		Version:             r.EntitlementVersion,
	}
	// An explicit zero retry limit disables retries; an absent field uses
	// the same default as a directly configured client.
	entitlement.AutoRetry511Limit = 1
	if r.AutoRetry511Limit != nil {
		entitlement.AutoRetry511Limit = *r.AutoRetry511Limit
		entitlement.AutoRetry511LimitSet = *r.AutoRetry511Limit == 0
	}
	// GMS's carrier protobuf defaults this flag to true. Keep explicit false
	// distinct from an omitted field when loading application-supplied records.
	if r.UseServerRetryAfterDelay != nil {
		entitlement.UseServerRetryAfterDelay = *r.UseServerRetryAfterDelay
	}
	if r.AppName != nil {
		entitlement.AppName = *r.AppName
		entitlement.OmitAppName = *r.AppName == ""
	}
	if r.TimeoutSeconds > 0 {
		entitlement.Timeout = time.Duration(r.TimeoutSeconds) * time.Second
	}
	return entitlement
}
