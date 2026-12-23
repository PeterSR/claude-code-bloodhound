// Package account works out which Claude account a config dir is logged in
// to, from Claude Code's own state file, and records it in the store's login
// history so turns and /usage readings can be attributed per account.
//
// Transcripts carry no account id, so this is the only source. It is read on
// every ingest and every poll, and a switch counts from the moment it is first
// seen. That is imprecise around a /login and accepted as such.
package account

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/PeterSR/claude-code-bloodhound/internal/config"
	"github.com/PeterSR/claude-code-bloodhound/internal/store"
)

// Identity is a dir's current login, as the state file reports it.
type Identity struct {
	store.AccountIdentity
	// OAuth is false for a dir with no subscription login (API key, Bedrock,
	// Vertex). Such a dir gets a synthetic per-dir account and has no /usage
	// meter to poll.
	OAuth bool
}

type stateFile struct {
	OAuthAccount *struct {
		AccountUUID               string `json:"accountUuid"`
		EmailAddress              string `json:"emailAddress"`
		OrganizationUUID          string `json:"organizationUuid"`
		OrganizationName          string `json:"organizationName"`
		OrganizationRateLimitTier string `json:"organizationRateLimitTier"`
		UserRateLimitTier         string `json:"userRateLimitTier"`
	} `json:"oauthAccount"`
}

// Read reports who dir is logged in to. A missing state file, or one with no
// OAuth login, is not an error: it yields the dir's synthetic account. A state
// file that exists but will not parse is an error, because Claude Code
// rewrites it constantly and a torn read must not be mistaken for a logout.
//
// A dir that is not there, behind a dead link or closed to this user is an error
// too, whatever ~/.claude.json says: that file is beside ~/.claude, so it can be
// read then, but the dir may be one that has a login of its own. The same goes
// for a state file behind a dead link. Only a machine that has neither ~/.claude
// nor its state file has nobody signed in yet.
func Read(dir string) (Identity, error) {
	synthetic := Identity{AccountIdentity: store.AccountIdentity{AccountUUID: "dir:" + config.ClaudeDirKey(dir)}}

	if _, err := os.Stat(dir); err != nil {
		if notUsedYet(dir) {
			return synthetic, nil
		}
		return Identity{}, err
	}
	if _, err := os.Lstat(filepath.Join(dir, ".claude.json")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return Identity{}, err
	}
	file := config.ClaudeStateFile(dir)
	data, err := os.ReadFile(file)
	if errors.Is(err, os.ErrNotExist) {
		if _, lerr := os.Lstat(file); errors.Is(lerr, os.ErrNotExist) {
			return synthetic, nil
		}
	}
	if err != nil {
		return Identity{}, err
	}
	var sf stateFile
	if err := json.Unmarshal(data, &sf); err != nil {
		return Identity{}, fmt.Errorf("parse %s: %w", file, err)
	}
	oa := sf.OAuthAccount
	if oa == nil || oa.AccountUUID == "" {
		return synthetic, nil
	}
	tier := oa.OrganizationRateLimitTier
	if tier == "" {
		tier = oa.UserRateLimitTier
	}
	return Identity{
		AccountIdentity: store.AccountIdentity{
			AccountUUID:   oa.AccountUUID,
			OrgUUID:       oa.OrganizationUUID,
			Email:         oa.EmailAddress,
			OrgName:       oa.OrganizationName,
			RateLimitTier: tier,
		},
		OAuth: true,
	}, nil
}

// notUsedYet reports whether dir is ~/.claude on a machine without Claude Code.
func notUsedYet(dir string) bool {
	if !config.IsDefaultClaudeDir(dir) {
		return false
	}
	_, derr := os.Lstat(dir)
	_, ferr := os.Lstat(config.ClaudeStateFile(dir))
	return errors.Is(derr, os.ErrNotExist) && errors.Is(ferr, os.ErrNotExist)
}

// ErrNotSeen is returned for an account that no ingest or poll has recorded yet.
var ErrNotSeen = errors.New("account not seen yet")

// Current returns the recorded account that dir is logged in to right now,
// without recording anything itself.
func Current(ctx context.Context, s *store.Store, dir string) (store.Account, Identity, error) {
	ident, err := Read(dir)
	if err != nil {
		return store.Account{}, Identity{}, err
	}
	accts, err := s.ListAccounts(ctx)
	if err != nil {
		return store.Account{}, Identity{}, err
	}
	for _, a := range accts {
		if a.AccountUUID == ident.AccountUUID && a.OrgUUID == ident.OrgUUID {
			return a, ident, nil
		}
	}
	return store.Account{}, ident, ErrNotSeen
}

// Spending is the recorded account whose limits a session spends, and whether it
// has any. One whose settings replace the login, with an API key for example, has
// none that is known.
//
// That is who its config dir is signed in to at this moment. The account of the
// session's newest turn, which the rest of bloodhound goes by, lags behind a
// session that was just moved to another account. It is the fallback for a state
// file that cannot be read.
func Spending(ctx context.Context, s *store.Store, sessionUUID, dir string) (acct store.Account, metered bool, err error) {
	if dir != "" {
		acct, ident, err := Current(ctx, s, dir)
		if err == nil || errors.Is(err, ErrNotSeen) {
			replaced, rerr := config.LoginReplacedBy(dir)
			if rerr != nil {
				return store.Account{}, false, rerr
			}
			return acct, ident.OAuth && len(replaced) == 0, err
		}
	}
	id, err := s.AccountForSessionIn(ctx, sessionUUID, config.ClaudeDirKey(dir))
	if err != nil {
		return store.Account{}, false, err
	}
	accts, err := s.ListAccounts(ctx)
	if err != nil {
		return store.Account{}, false, err
	}
	for _, a := range accts {
		if a.ID == id {
			return a, true, nil
		}
	}
	return store.Account{}, false, ErrNotSeen
}

// Observe reads dir's login and records it, returning the account id. A dir that
// is gone or empty can be a drive that is not mounted, so it gets no other login
// than it had.
func Observe(ctx context.Context, s *store.Store, dir string, now time.Time) (int64, Identity, error) {
	ident, err := Read(dir)
	if err != nil {
		return 0, Identity{}, err
	}
	key := config.ClaudeDirKey(dir)
	if goneOrEmpty(dir) {
		logins, err := s.LoginsFor(ctx, key)
		if err != nil {
			return 0, Identity{}, err
		}
		if n := len(logins); n > 0 {
			if now, _, err := Current(ctx, s, dir); err != nil || now.ID != logins[n-1].AccountID {
				return 0, Identity{}, fmt.Errorf("%s was in use and has nothing in it now", dir)
			}
		}
	}
	def, err := config.DefaultClaudeDir()
	if err != nil {
		return 0, Identity{}, err
	}
	id, err := s.ObserveLogin(ctx, key, key == config.ClaudeDirKey(def), ident.AccountIdentity, now.UnixMilli())
	if err != nil {
		return 0, Identity{}, err
	}
	return id, ident, nil
}

func goneOrEmpty(dir string) bool {
	f, err := os.Open(dir)
	if err != nil {
		return errors.Is(err, os.ErrNotExist)
	}
	defer f.Close()
	_, err = f.Readdirnames(1)
	return errors.Is(err, io.EOF)
}
