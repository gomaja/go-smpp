package gosmpp

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"math"
	"math/rand/v2"
	"net"
	"time"

	"github.com/gomaja/go-smpp/data"
	"github.com/gomaja/go-smpp/pdu"
)

type RebindPolicy struct {
	InitialDelay, MaximumDelay time.Duration
	Multiplier, Jitter         float64
	MaxAttempts                int
	StableAfter                time.Duration
	// Retry runs before scheduling each reconnect. Attempt is one-based.
	// The first decision uses the lost connection's error. Each failed
	// dial or bind supplies the error for the next decision.
	Retry func(RebindFailure) bool
}

type RebindFailureKind uint8

const (
	RebindFailureTransport RebindFailureKind = iota
	RebindFailureTLS
	RebindFailureAuth
	RebindFailureThrottled
	RebindFailureProtocol
	RebindFailureOther
)

type RebindFailure struct {
	Attempt    int
	Err        error
	BindStatus data.CommandStatusType
	Kind       RebindFailureKind
}

func (p RebindPolicy) enabled() bool {
	return p.InitialDelay != 0 || p.MaximumDelay != 0 || p.Multiplier != 0 || p.Jitter != 0 || p.MaxAttempts != 0 || p.StableAfter != 0 || p.Retry != nil
}

func (p RebindPolicy) valid() bool {
	return p.InitialDelay >= 0 && p.MaximumDelay >= 0 && (p.MaximumDelay == 0 || p.MaximumDelay >= p.InitialDelay) && p.MaxAttempts >= 0 && p.StableAfter >= 0 && (p.Multiplier == 0 || p.Multiplier >= 1) && !math.IsInf(p.Multiplier, 0) && p.Jitter >= 0 && p.Jitter <= 1
}

func (p RebindPolicy) delay(attempt int) time.Duration {
	if p.InitialDelay == 0 {
		return 0
	}
	capDelay := p.MaximumDelay
	if capDelay == 0 {
		capDelay = max(time.Minute, p.InitialDelay)
	}
	multiplier := p.Multiplier
	if multiplier == 0 {
		multiplier = 2
	}
	d := min(float64(capDelay), float64(p.InitialDelay)*math.Pow(multiplier, float64(attempt-1)))
	if p.Jitter > 0 {
		d *= 1 + (2*rand.Float64()-1)*p.Jitter
	}
	if d >= float64(capDelay) {
		return capDelay
	}
	return time.Duration(d)
}

func classifyRebind(attempt int, err error) RebindFailure {
	f := RebindFailure{Attempt: attempt, Err: err, Kind: RebindFailureOther}
	var b BindError
	var bp *BindError
	if errors.As(err, &bp) {
		b = *bp
	}
	var cert *tls.CertificateVerificationError
	var unknown x509.UnknownAuthorityError
	var invalid x509.CertificateInvalidError
	var host x509.HostnameError
	var roots x509.SystemRootsError
	var decode *pdu.DecodeError
	var network net.Error
	switch {
	case bp != nil || errors.As(err, &b):
		f.BindStatus = b.CommandStatus
		switch b.CommandStatus {
		case data.ESME_RINVPASWD, data.ESME_RINVSYSID, data.ESME_RBINDFAIL, data.ESME_RINVSYSTYP:
			f.Kind = RebindFailureAuth
		case data.ESME_RTHROTTLED, data.ESME_RSYSERR:
			f.Kind = RebindFailureThrottled
		default:
			f.Kind = RebindFailureProtocol
		}
	case errors.As(err, &cert) || errors.As(err, &unknown) || errors.As(err, &invalid) || errors.As(err, &host) || errors.As(err, &roots):
		f.Kind = RebindFailureTLS
	case errors.Is(err, ErrUnexpectedResponse) || errors.As(err, &decode) || errors.Is(err, pdu.ErrInvalidCommandLength) || errors.Is(err, pdu.ErrEncode):
		f.Kind = RebindFailureProtocol
	case errors.As(err, &network) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, net.ErrClosed) || errors.Is(err, ErrKeepaliveTimeout):
		f.Kind = RebindFailureTransport
	}
	return f
}

func (p RebindPolicy) retry(f RebindFailure) bool {
	if p.Retry != nil {
		return p.Retry(f)
	}
	return f.Kind != RebindFailureAuth && f.Kind != RebindFailureTLS && f.Kind != RebindFailureProtocol
}
