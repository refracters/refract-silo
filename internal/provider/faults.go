package provider

import (
	"context"
	"errors"
	"net/http"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/refracters/refract-silo/internal/refract"
)

func fault(code pluginv1.WatchSyncFaultCode, message string) *pluginv1.WatchSyncFault {
	return &pluginv1.WatchSyncFault{Code: code, SafeMessage: message}
}

func faultWithRetry(code pluginv1.WatchSyncFaultCode, message string, retryAfter time.Duration) *pluginv1.WatchSyncFault {
	f := fault(code, message)
	if retryAfter > 0 {
		f.RetryAfter = durationpb.New(retryAfter)
	}
	return f
}

const (
	codeTemporary   = pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_TEMPORARY
	codeRateLimited = pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_RATE_LIMITED
	codeInvalidCred = pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_INVALID_CREDENTIAL
	codePermission  = pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_PERMISSION_DENIED
	codeInvalidReq  = pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_INVALID_REQUEST
	codePermanent   = pluginv1.WatchSyncFaultCode_WATCH_SYNC_FAULT_CODE_PERMANENT

	statusApplied  = pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_APPLIED
	statusNoChange = pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_NO_CHANGE
	statusRetry    = pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_RETRY
	statusRejected = pluginv1.WatchSyncApplyStatus_WATCH_SYNC_APPLY_STATUS_REJECTED
)

// Messages shown to Silo operators. None carries a credential or a response
// body: at most a Refract problem code, a detail slug and a request id.
const (
	msgReconnect      = "Refract refused the connection's credentials. Connect Refract again from the profile's watch-provider settings."
	msgScope          = "The Refract credential lacks a permission this sync needs. Connect Refract again and allow every permission it asks for; a personal key needs profile:read, library:write, history:write and ratings:write."
	msgRateLimited    = "Refract's request limit for this account is spent for now."
	msgUnavailable    = "Refract is unavailable right now."
	msgUnreachable    = "Refract could not be reached."
	msgOutOfTime      = "Not enough time was left in this call; Silo will send it again."
	msgResetRequested = "Refract asked for a full resync while this sync was reading its changes; the next sync reads everything again."
)

// connectionError is a failure that concerns the whole connection rather
// than one event: rejected credentials, a missing scope. ApplyEvents and
// ListRemoteState return it as the response's fault.
type connectionError struct {
	fault *pluginv1.WatchSyncFault
}

func (e *connectionError) Error() string { return e.fault.GetSafeMessage() }

// outcome is how one event or one page ended.
type outcome struct {
	status pluginv1.WatchSyncApplyStatus
	fault  *pluginv1.WatchSyncFault
}

func applied() outcome  { return outcome{status: statusApplied} }
func noChange() outcome { return outcome{status: statusNoChange} }

func rejected(code pluginv1.WatchSyncFaultCode, message string) outcome {
	return outcome{status: statusRejected, fault: fault(code, message)}
}

func retry(code pluginv1.WatchSyncFaultCode, message string, after time.Duration) outcome {
	return outcome{status: statusRetry, fault: faultWithRetry(code, message, after)}
}

// classify maps an error from a Refract call to an event outcome. A
// connection-wide error is returned as the second value instead.
func classify(err error) (outcome, *connectionError) {
	var connErr *connectionError
	if errors.As(err, &connErr) {
		return outcome{}, connErr
	}
	var noMatch *noMatchError
	if errors.As(err, &noMatch) {
		return rejected(codePermanent, noMatch.Error()), nil
	}
	var unusable *unusableMediaError
	if errors.As(err, &unusable) {
		return rejected(codeInvalidReq, unusable.Error()), nil
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return retry(codeTemporary, msgOutOfTime, 0), nil
	}
	if apiErr, ok := refract.AsAPIError(err); ok {
		switch {
		case apiErr.Status == http.StatusUnauthorized:
			return outcome{}, &connectionError{fault: fault(codeInvalidCred, msgReconnect)}
		case apiErr.Status == http.StatusForbidden:
			return outcome{}, &connectionError{fault: fault(codePermission, msgScope)}
		case apiErr.Status == http.StatusTooManyRequests:
			return retry(codeRateLimited, msgRateLimited, apiErr.RetryAfter), nil
		case apiErr.Status >= 500:
			return retry(codeTemporary, msgUnavailable+" "+apiErr.Error()+".", apiErr.RetryAfter), nil
		case apiErr.Status == http.StatusConflict &&
			(apiErr.Code == "CONFLICT" && apiErr.Detail == "" || apiErr.Code == "IDEMPOTENCY_KEY_IN_USE"):
			return retry(codeTemporary, "Another change to this title ran at the same moment on Refract ("+apiErr.Error()+").", 0), nil
		case apiErr.Status == http.StatusBadRequest:
			return rejected(codeInvalidReq, apiErr.Error()+"."), nil
		default:
			return rejected(codePermanent, apiErr.Error()+"."), nil
		}
	}
	var oauthErr *refract.OAuthError
	if errors.As(err, &oauthErr) {
		return outcome{}, &connectionError{fault: fault(codeInvalidCred, msgReconnect)}
	}
	var transport *refract.TransportError
	if errors.As(err, &transport) {
		return retry(codeTemporary, msgUnreachable, 0), nil
	}
	return retry(codeTemporary, "The event could not be sent to Refract.", 0), nil
}

// pageFault maps an error from a Refract read to a traversal fault.
func pageFault(err error) *pluginv1.WatchSyncFault {
	result, connErr := classify(err)
	if connErr != nil {
		return connErr.fault
	}
	if result.status == statusRetry {
		return result.fault
	}
	// A read Refract refuses outright (a 404 from an endpoint this Refract
	// does not serve yet, a 4xx) is retried at the next sync rather than
	// failing the connection.
	return faultWithRetry(codeTemporary, result.fault.GetSafeMessage(), 0)
}
