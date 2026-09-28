package usage

import (
	"context"
	"fmt"
)

// Modes for Collect, matching the usage_source config key.
const (
	ModeAuto = "auto" // api, falling back to the pty
	ModeAPI  = "api"  // api only
	ModePTY  = "pty"  // pty only
)

// ValidMode reports whether m is a usage_source value Collect understands.
// Empty counts as ModeAuto.
func ValidMode(m string) bool {
	switch m {
	case "", ModeAuto, ModeAPI, ModePTY:
		return true
	}
	return false
}

// CollectOptions configures Collect.
type CollectOptions struct {
	Mode string // "" => ModeAuto
	API  APIOptions
	PTY  Options
	// Cadence remembers backoff and plans across calls. Optional: a one-shot
	// caller has nothing to remember, the daemon passes one it keeps.
	Cadence *Cadence

	// Seams for tests. nil => FetchAPI / Fetch.
	fetchAPI func(context.Context, APIOptions) (Result, error)
	fetchPTY func(context.Context, Options) (Result, error)
}

// Collect reads one account's usage from the source Mode picks. In ModeAuto
// it asks the api first and drives the pty only when the api cannot answer.
//
// fallback is why the api did not answer when the pty did, so the caller can
// log it; it is nil when the api answered or was never asked. err is the
// error of the source that produced res, as with Fetch and FetchAPI.
func Collect(ctx context.Context, opts CollectOptions) (res Result, fallback error, err error) {
	fetchAPI, fetchPTY := opts.fetchAPI, opts.fetchPTY
	if fetchAPI == nil {
		fetchAPI = FetchAPI
	}
	if fetchPTY == nil {
		fetchPTY = Fetch
	}
	// The cadence is kept per config dir, whichever source reads it.
	dir := opts.API.ConfigDir
	if dir == "" {
		dir = opts.PTY.ConfigDir
	}

	switch opts.Mode {
	case ModePTY:
		res, err = fetchPTY(ctx, opts.PTY)
		opts.Cadence.notePTY(dir, res, err)
		return res, nil, err
	case ModeAPI:
		res, err = fetchAPI(ctx, opts.API)
		opts.Cadence.noteAPI(dir, res, err)
		return res, nil, err
	case "", ModeAuto:
	default:
		return Result{}, nil, fmt.Errorf("unknown usage source %q (want auto, api or pty)", opts.Mode)
	}

	if until, reason := opts.Cadence.apiBlocked(dir); reason != nil {
		fallback = fmt.Errorf("%w until %s", reason, until.Local().Format("15:04:05"))
	} else {
		res, err = fetchAPI(ctx, opts.API)
		opts.Cadence.noteAPI(dir, res, err)
		if err == nil {
			return res, nil, nil
		}
		fallback = err
	}
	// The caller's own deadline or shutdown is not the api's fault, and
	// starting a 10s pty on a cancelled context would only fail slower.
	if ctx.Err() != nil {
		return res, nil, ctx.Err()
	}
	res, err = fetchPTY(ctx, opts.PTY)
	opts.Cadence.notePTY(dir, res, err)
	return res, fallback, err
}
