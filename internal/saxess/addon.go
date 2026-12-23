package saxess

import (
	"cmp"
	"context"
	"encoding/hex"
	"errors"
	"maps"
	"net/mail"
	"slices"
	"strings"
	"time"

	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/authn/factor"
)

// The operations of the add-on, which serves bedrock-authn as a FactorProvider.
// An operator is the subject of bedrock-authn, the UID of a Credential.

const (
	addonInviteTTL = 10 * time.Minute
	// The caps are per use, so that nobody who only knows a user name can block
	// a second factor with sign-ins.
	maxLiveChallenges   = 3
	maxChallengesPerUse = 128
	// Also the approved and consumed ones, so that one subject, who approves on
	// an own phone, stays far from the cap of the use.
	maxChallengesPerSubject = 8
	maxDevicesPerSubject    = 5
	maxChallengeTTL         = 5 * time.Minute
)

var (
	ErrUnknownSubject    = errors.New("unknown sAxess subject")
	ErrUnknownChallenge  = errors.New("unknown or expired sAxess challenge")
	ErrChallengeConflict = errors.New("another sAxess challenge has this id")
	ErrChallengeBusy     = errors.New("too many sAxess challenges")
	ErrEmailRequired     = errors.New("sAxess requires an email address")
	ErrEmailTaken        = errors.New("another sAxess user has this email address")
)

// Enrol starts the enrolment of a device for the subject. It forgets older
// subjects of the user name: they belong to Credentials that are gone.
func (b *Backend) Enrol(ctx context.Context, subject, username, email string) (EnrollmentInvite, error) {
	if !validField(subject, 128) || !validStored(username, 254) {
		return EnrollmentInvite{}, ErrEnrollmentRejected
	}
	if address, err := mail.ParseAddress(email); err != nil || address.Address != email || !validStored(email, 254) {
		return EnrollmentInvite{}, ErrEmailRequired
	}
	token, err := credential()
	if err != nil {
		return EnrollmentInvite{}, err
	}
	payload, err := credential()
	if err != nil {
		return EnrollmentInvite{}, err
	}
	invite := EnrollmentInvite{Token: token, Payload: payload}
	err = b.update(ctx, func(s *State, now time.Time) error {
		s.prune(now)
		for id, other := range s.Operators {
			if id != subject && other.Username == username {
				s.forget(id)
			}
		}
		var maxUserID int64
		for id, other := range s.Operators {
			if id != subject && strings.EqualFold(other.Email, email) && s.inUse(id) {
				return ErrEmailTaken
			}
			maxUserID = max(maxUserID, other.UserID)
		}
		op, exists := s.Operators[subject]
		// Subjects without a device, such as of a user who is gone, give up
		// their places only when they are needed: until then the add-on still
		// knows them.
		if !exists && len(s.Operators) >= 128 {
			for id := range s.Operators {
				if !s.inUse(id) {
					s.forget(id)
				}
			}
		}
		maps.DeleteFunc(s.Invites, func(_ string, i StoredInvite) bool { return i.OperatorID == subject })
		if (!exists && len(s.Operators) >= 128) || len(s.Invites) >= 128 || maxUserID >= (1<<53)-1 {
			return ErrStateFull
		}
		if op.UserID == 0 {
			op.UserID = maxUserID + 1
		}
		if s.Operators == nil {
			s.Operators = make(map[string]Operator)
		}
		if s.Invites == nil {
			s.Invites = make(map[string]StoredInvite)
		}
		op.Username, op.Email, op.Active = username, email, true
		s.Operators[subject] = op
		invite.ExpiresAt = now.Add(addonInviteTTL)
		s.Invites[credentialDigest(token)] = StoredInvite{OperatorID: subject, Payload: payload, ExpiresAt: invite.ExpiresAt}
		return nil
	})
	if err != nil {
		return EnrollmentInvite{}, err
	}
	return invite, nil
}

// A subject without an open invite and without a device gives up its email
// address, so that revoking frees it for another user.
func (s *State) inUse(operatorID string) bool {
	for _, invite := range s.Invites {
		if invite.OperatorID == operatorID {
			return true
		}
	}
	for _, device := range s.Devices {
		if device.OperatorID == operatorID {
			return true
		}
	}
	return false
}

// forget removes everything of an operator but the approval history.
func (s *State) forget(operatorID string) {
	delete(s.Operators, operatorID)
	maps.DeleteFunc(s.Invites, func(_ string, i StoredInvite) bool { return i.OperatorID == operatorID })
	maps.DeleteFunc(s.Devices, func(_ string, d Device) bool {
		if d.OperatorID != operatorID {
			return false
		}
		delete(s.Tokens, d.TokenDigest)
		return true
	})
	maps.DeleteFunc(s.Challenges, func(_ string, c StoredChallenge) bool { return c.OperatorID == operatorID })
}

// ForgetSubject succeeds for an unknown subject.
func (b *Backend) ForgetSubject(ctx context.Context, subject string) error {
	return b.update(ctx, func(s *State, now time.Time) error {
		s.prune(now)
		s.forget(subject)
		return nil
	})
}

// SubjectState is ready when a device of the subject can approve now.
func (b *Backend) SubjectState(ctx context.Context, subject string) (string, error) {
	state := factor.StatePending
	err := b.withState(ctx, false, func(s *State, _ time.Time) error {
		if _, ok := s.Operators[subject]; !ok {
			return ErrUnknownSubject
		}
		for id := range s.Devices {
			if s.approvedDevice(subject, id) {
				state = factor.StateReady
			}
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	return state, nil
}

// StartFactorChallenge puts a request of bedrock-authn on the phones of the
// subject and returns when it ends. The same id and request again get the same
// answer. The id stays between bedrock-authn and the add-on: the phone knows
// the challenge by a nonce of its own.
func (b *Backend) StartFactorChallenge(ctx context.Context, id string, request factor.ChallengeRequest) (time.Time, error) {
	decoded, err := hex.DecodeString(id)
	if err != nil || len(decoded) != 32 || !validField(request.Subject, 128) || !validField(request.Code, 16) ||
		(request.Use != iamv1.FactorUseSignIn && request.Use != iamv1.FactorUseSecondFactor) {
		return time.Time{}, ErrInvalidChallenge
	}
	nonce, err := credential()
	if err != nil {
		return time.Time{}, err
	}
	requested := request.ExpiresAt.UTC()
	var expiresAt time.Time
	err = b.update(ctx, func(s *State, now time.Time) error {
		s.prune(now)
		live, held, total := 0, 0, 0
		for _, c := range s.Challenges {
			if c.BrowserTransactionID == id {
				if c.OperatorID != request.Subject || c.Use != request.Use || c.Code != request.Code || !c.RequestedExpiry.Equal(requested) {
					return ErrChallengeConflict
				}
				expiresAt = c.ExpiresAt
				return nil
			}
			if c.Use == request.Use {
				total++
				if c.OperatorID == request.Subject {
					held++
					if c.State == ChallengePending {
						live++
					}
				}
			}
		}
		if op := s.Operators[request.Subject]; !op.Active || op.Email == "" {
			return ErrUnknownSubject
		}
		expiresAt = requested
		if latest := now.Add(maxChallengeTTL); expiresAt.After(latest) {
			expiresAt = latest
		}
		if !now.Before(expiresAt) {
			return ErrInvalidChallenge
		}
		if live >= maxLiveChallenges || held >= maxChallengesPerSubject || total >= maxChallengesPerUse {
			return ErrChallengeBusy
		}
		if s.Challenges == nil {
			s.Challenges = make(map[string]StoredChallenge)
		}
		s.Challenges[nonce] = StoredChallenge{
			Challenge: Challenge{Nonce: nonce, OperatorID: request.Subject, BrowserTransactionID: id, State: ChallengePending, ExpiresAt: expiresAt},
			CreatedAt: now, Use: request.Use, Code: request.Code, RequestedExpiry: requested,
		}
		return nil
	})
	if err != nil {
		return time.Time{}, err
	}
	return expiresAt, nil
}

// FactorChallenge returns the subject and the state of a challenge. An approval
// counts only while the device that gave it is approved.
func (b *Backend) FactorChallenge(ctx context.Context, id string) (string, string, error) {
	var found StoredChallenge
	var trusted bool
	err := b.withState(ctx, false, func(s *State, now time.Time) error {
		for _, c := range s.Challenges {
			if c.Use != "" && c.BrowserTransactionID == id && now.Before(c.ExpiresAt) {
				found, trusted = c, s.approvedDevice(c.OperatorID, c.DeviceID)
				return nil
			}
		}
		return ErrUnknownChallenge
	})
	if err != nil {
		return "", "", err
	}
	subject := found.OperatorID
	switch {
	case found.State == ChallengePending:
		return subject, factor.StatePending, nil
	case found.State == ChallengeDenied || !trusted:
		return subject, factor.StateDenied, nil
	}
	_, err = b.RedeemBrowserApproval(ctx, subject, id, found.Nonce)
	switch {
	// Such as a replica whose clock is behind the one that took the approval.
	case errors.Is(err, ErrInvalidChallenge):
		return subject, factor.StatePending, nil
	case err != nil:
		return "", "", err
	}
	return subject, factor.StateApproved, nil
}

// EnrolledDevice is a device as an administrator sees it.
type EnrolledDevice struct {
	ID           string
	Subject      string
	Username     string
	DeviceType   string
	Fingerprint  string
	PublicKey    string
	Status       string
	RegisteredAt time.Time
}

// Devices lists the devices by user name.
func (b *Backend) Devices(ctx context.Context) ([]EnrolledDevice, error) {
	var devices []EnrolledDevice
	err := b.withState(ctx, false, func(s *State, now time.Time) error {
		devices = nil
		for id, d := range s.Devices {
			if s.abandoned(d, now) {
				continue
			}
			status := "pending"
			if d.Approved {
				status = "approved"
			}
			devices = append(devices, EnrolledDevice{
				ID: id, Subject: d.OperatorID, Username: s.Operators[d.OperatorID].Username, DeviceType: d.DeviceType,
				Fingerprint: d.Fingerprint, PublicKey: d.PublicKey, Status: status, RegisteredAt: d.RegisteredAt,
			})
		}
		slices.SortFunc(devices, func(a, b EnrolledDevice) int {
			return cmp.Or(strings.Compare(a.Username, b.Username), strings.Compare(a.ID, b.ID))
		})
		return nil
	})
	if err != nil {
		return nil, err
	}
	return devices, nil
}

// abandoned is a device of the add-on that no administrator approved in a day.
// Only the add-on records user names.
func (s *State) abandoned(d Device, now time.Time) bool {
	return !d.Approved && !d.Revoked && s.Operators[d.OperatorID].Username != "" && !now.Before(d.RegisteredAt.Add(24*time.Hour))
}
