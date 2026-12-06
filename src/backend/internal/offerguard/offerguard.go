// Package offerguard enforces Offer Factory rules before a transaction enters
// the workflow engine: service availability inside the caller's offer, amount
// bounds, rolling daily/monthly volume and velocity — then resolves which auth
// method the confirm step must demand (docs 05 §4; audit gaps G2/G3).
//
// It fails closed on purpose: if we cannot establish the caller's limits, the
// transaction is refused rather than allowed through unmetered.
package offerguard

import (
	"context"
	"errors"
	"os"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	store "github.com/hieumai1507/hpay-backend/internal/store/gen"
)

// Sentinel violations — the API layer maps each to a stable ERR_* code.
var (
	ErrServiceNotInOffer = errors.New("service is not part of your plan")
	ErrServiceDisabled   = errors.New("service is turned off in your plan")
	ErrBelowMin          = errors.New("amount is below the service minimum")
	ErrLimitPerTxn       = errors.New("amount exceeds the per-transaction limit")
	ErrLimitDaily        = errors.New("daily limit exceeded")
	ErrLimitMonthly      = errors.New("monthly limit exceeded")
	ErrTooFrequent       = errors.New("transactions too frequent, please try again shortly")
	ErrOfferInactive     = errors.New("offer is inactive")
)

// Decision is the guard's verdict for an allowed transaction.
type Decision struct {
	OfferServiceID uuid.UUID
	AuthMethod     string // none | pin | otp | 2fa
}

// DefaultOfferCode is used when a user has no explicit user_offers row, so the
// transaction is still metered by a real package instead of running unlimited.
// It is the most restrictive customer offer (docs/specs/w3-offer-limits).
// Override with DEFAULT_OFFER_CODE.
const DefaultOfferCode = "OFFER_CUST_L0"

type Guard struct {
	q            *store.Queries
	defaultOffer string
}

func New(pool *pgxpool.Pool) *Guard { return NewWithQueries(store.New(pool)) }

// NewWithQueries lets callers share an existing Queries handle (tests, tx reuse).
// LockUserWindows serializes one user's limit-window checks with a transaction-scoped advisory lock
// (BUG-0017, BUG-0021): released at commit, so the second of two racing starts sees the first one's
// volume when it runs CheckWindows. Take it on the transaction that will insert the counted row.
func LockUserWindows(ctx context.Context, tx pgx.Tx, userID uuid.UUID) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('limit-window:' || $1::text, 0))`, userID)
	return err
}

func NewWithQueries(q *store.Queries) *Guard {
	code := os.Getenv("DEFAULT_OFFER_CODE")
	if code == "" {
		code = DefaultOfferCode
	}
	return &Guard{q: q, defaultOffer: code}
}

// Check runs every offer rule for (user, service, amount). On success it returns
// the auth method required for this amount tier.
func (g *Guard) Check(ctx context.Context, userID uuid.UUID, serviceCode string, txnType store.TxnType, amount int64) (Decision, error) {
	lim, err := g.resolve(ctx, userID, serviceCode)
	if err != nil {
		return Decision{}, err
	}
	if err := lim.checkAmount(amount); err != nil {
		return Decision{}, err
	}

	if err := g.checkWindows(ctx, lim, userID, txnType, amount); err != nil {
		return Decision{}, err
	}
	method, err := g.authFor(ctx, lim.ID, amount)
	if err != nil {
		return Decision{}, err
	}
	return Decision{OfferServiceID: lim.ID, AuthMethod: method}, nil
}

// CheckWindows re-runs the offer rules that can change while a request waits for its credential:
// offer active, service enabled, minimum and per-transaction cap, and the daily and monthly
// volume and the interval throttle. The engine calls it when a held request is confirmed, inside the transaction that
// starts the workflow and under a per-user lock, because a request waiting for its credential
// does not count toward the quota: the check made at request time cannot see its siblings
// (BUG-0017, BE-H2). The volume is counted from when each transaction started, so a request
// made before midnight and confirmed after it uses the new day. The amount is checked together
// with its fee, as the volume sum includes fees.
func (g *Guard) CheckWindows(ctx context.Context, userID uuid.UUID, serviceCode string, txnType store.TxnType, amount, fee int64) error {
	lim, err := g.resolve(ctx, userID, serviceCode)
	if err != nil {
		return err
	}
	if err := lim.checkAmount(amount); err != nil {
		return err
	}
	return g.checkWindows(ctx, lim, userID, txnType, amount+fee)
}

func (g *Guard) checkWindows(ctx context.Context, cfg limits, userID uuid.UUID, txnType store.TxnType, amount int64) error {
	now := time.Now()
	startOfDay, startOfMonth := windowStarts(now)
	if cfg.DailyLimit > 0 {
		used, err := g.volumeSince(ctx, userID, txnType, startOfDay)
		if err != nil {
			return err
		}
		if used+amount > cfg.DailyLimit {
			return ErrLimitDaily
		}
	}
	if cfg.MonthlyLimit > 0 {
		used, err := g.volumeSince(ctx, userID, txnType, startOfMonth)
		if err != nil {
			return err
		}
		if used+amount > cfg.MonthlyLimit {
			return ErrLimitMonthly
		}
	}
	if cfg.IntervalSeconds > 0 {
		last, err := g.q.LastUserTxnAt(ctx, store.LastUserTxnAtParams{InitiatedBy: userID, Type: txnType})
		if err != nil {
			return err
		}
		if last.Valid && now.Sub(last.Time) < time.Duration(cfg.IntervalSeconds)*time.Second {
			return ErrTooFrequent
		}
	}
	return nil
}

// vietnamZone is UTC+7 with no daylight saving. A fixed offset avoids depending on tzdata,
// which the distroless image does not ship (constitution C-12).
var vietnamZone = time.FixedZone("Asia/Ho_Chi_Minh", 7*60*60)

// windowStarts returns the start of the current day and month in Vietnam time.
func windowStarts(now time.Time) (day, month time.Time) {
	n := now.In(vietnamZone)
	return time.Date(n.Year(), n.Month(), n.Day(), 0, 0, 0, 0, vietnamZone),
		time.Date(n.Year(), n.Month(), 1, 0, 0, 0, 0, vietnamZone)
}

// limits is the resolved offer_services row plus whether its offer is active.
type limits struct {
	ID              uuid.UUID
	IsEnabled       bool
	MinAmount       int64
	MaxAmountPerTxn int64
	DailyLimit      int64
	MonthlyLimit    int64
	IntervalSeconds int32
	offerActive     bool
	OfferCode       string
}

// checkAmount runs the four per-transaction rules in a fixed order: offer active, service enabled,
// at least the minimum, at most the per-transaction cap (0 means no cap). Check, CheckAmount and
// CheckWindows all use it, so a caller sees the same error whichever entry point it came through.
// The order is part of the contract (precedence_test.go).
func (l limits) checkAmount(amount int64) error {
	if !l.offerActive {
		return ErrOfferInactive
	}
	if !l.IsEnabled {
		return ErrServiceDisabled
	}
	if amount < l.MinAmount {
		return ErrBelowMin
	}
	if l.MaxAmountPerTxn > 0 && amount > l.MaxAmountPerTxn {
		return ErrLimitPerTxn
	}
	return nil
}

// resolve finds the limits for (user, service). A user WITH an offer row is judged by
// that offer only: a missing service row is ErrServiceNotInOffer and an inactive offer
// blocks; neither falls back to the default offer. Only a user with NO offer row uses
// the default (most restrictive) offer.
func (g *Guard) resolve(ctx context.Context, userID uuid.UUID, serviceCode string) (limits, error) {
	assigned, err := g.q.HasUserOffer(ctx, userID)
	if err != nil {
		return limits{}, err
	}
	if assigned {
		row, err := g.q.GetOfferServiceForUser(ctx, store.GetOfferServiceForUserParams{UserID: userID, Code: serviceCode})
		if errors.Is(err, pgx.ErrNoRows) {
			return limits{}, ErrServiceNotInOffer
		}
		if err != nil {
			return limits{}, err
		}
		return limits{ID: row.ID, IsEnabled: row.IsEnabled, MinAmount: row.MinAmount, MaxAmountPerTxn: row.MaxAmountPerTxn,
			DailyLimit: row.DailyLimit, MonthlyLimit: row.MonthlyLimit, IntervalSeconds: row.IntervalSeconds,
			offerActive: row.OfferActive, OfferCode: row.OfferCode}, nil
	}
	row, err := g.q.GetOfferServiceByOfferCode(ctx, store.GetOfferServiceByOfferCodeParams{Code: g.defaultOffer, Code_2: serviceCode})
	if errors.Is(err, pgx.ErrNoRows) {
		return limits{}, ErrServiceNotInOffer
	}
	if err != nil {
		return limits{}, err
	}
	return limits{ID: row.ID, IsEnabled: row.IsEnabled, MinAmount: row.MinAmount, MaxAmountPerTxn: row.MaxAmountPerTxn,
		DailyLimit: row.DailyLimit, MonthlyLimit: row.MonthlyLimit, IntervalSeconds: row.IntervalSeconds,
		offerActive: row.OfferActive, OfferCode: row.OfferCode}, nil
}

// Limits returns the per-transaction, daily and monthly limits that apply to the user for a service.
func (g *Guard) Limits(ctx context.Context, userID uuid.UUID, serviceCode string) (OfferLimits, error) {
	lim, err := g.resolve(ctx, userID, serviceCode)
	if err != nil {
		return OfferLimits{}, err
	}
	if !lim.offerActive {
		return OfferLimits{}, ErrOfferInactive
	}
	return OfferLimits{OfferCode: lim.OfferCode, PerTxn: lim.MaxAmountPerTxn, Daily: lim.DailyLimit, Monthly: lim.MonthlyLimit}, nil
}

// OfferLimits is what the profile endpoint shows.
type OfferLimits struct {
	OfferCode string `json:"code"`
	PerTxn    int64  `json:"per_txn_limit"`
	Daily     int64  `json:"daily_limit"`
	Monthly   int64  `json:"monthly_limit"`
}

// CheckAmount is the per-transaction check only (no volume, no throttle), for paths that
// are not the engine: it still honors the offer, the enabled flag and the minimum.
func (g *Guard) CheckAmount(ctx context.Context, userID uuid.UUID, serviceCode string, amount int64) error {
	lim, err := g.resolve(ctx, userID, serviceCode)
	if err != nil {
		return err
	}
	return lim.checkAmount(amount)
}

func (g *Guard) volumeSince(ctx context.Context, userID uuid.UUID, txnType store.TxnType, since time.Time) (int64, error) {
	return g.q.SumUserTxnAmountSince(ctx, store.SumUserTxnAmountSinceParams{
		InitiatedBy: userID,
		Type:        txnType,
		StartedAt:   pgtype.Timestamptz{Time: since, Valid: true},
	})
}

// authFor picks the matrix tier covering amount (G3 — configured in DB, not
// hardcoded thresholds). Falls back to pin when no matrix row is configured. A matrix that cannot be
// READ is an error, never a fallback: answering "pin" there would lower an otp or 2fa requirement
// whenever the database hiccups (BUG-0022).
func (g *Guard) authFor(ctx context.Context, offerServiceID uuid.UUID, amount int64) (string, error) {
	rows, err := g.q.ListAuthMatrix(ctx, offerServiceID)
	if err != nil {
		return "", err
	}
	if len(rows) == 0 {
		return "pin", nil
	}
	for _, r := range rows {
		if amount < r.MinAmount {
			continue
		}
		if r.MaxAmount.Valid && amount >= r.MaxAmount.Int64 {
			continue
		}
		return string(r.AuthMethod), nil
	}
	// Amount above every configured ceiling — use the strictest (highest) tier.
	return string(rows[len(rows)-1].AuthMethod), nil
}
