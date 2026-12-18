package domain

import "errors"

var (
	ErrNotFound          = errors.New("not found")
	ErrInvalidTransition = errors.New("invalid state transition")
	ErrVersionConflict   = errors.New("version conflict: ride modified concurrently")
	ErrQuoteExpired      = errors.New("quote expired")
	ErrForbidden         = errors.New("forbidden")
	ErrActiveRideExists  = errors.New("rider already has an active ride")
	ErrNoDriverFound     = errors.New("no driver found")
	ErrOfferExpired      = errors.New("offer expired or already answered")
	ErrDriverNotOnline   = errors.New("driver not online")
)

var ErrRequestInProgress = errors.New("a request with this idempotency key is in progress; retry")
var ErrDriverBusy = errors.New("driver is on an offer or trip")
