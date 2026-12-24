package meta

import (
	"errors"
	"fmt"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"
)

// A write is unconfirmed from the moment its request leaves until an answer proves it was refused: whatever stops the command in between
// (a block, a lost answer, Ctrl+C, a full disk) must not read as "not sent".

// Begin forgets the previous action: a sync daemon runs many on one session.
func (s *Session) Begin() {
	if s != nil {
		s.wrote = false
	}
}

// Wrote says that a write request of this action left and nothing has proven its refusal.
func (s *Session) Wrote() bool { return s != nil && s.wrote }

// wire marks a write request as leaving. The caller runs undo only when nothing left or the answer is a plain refusal: an earlier step that landed stays marked.
func (s *Session) wire() (undo func()) {
	before := s.wrote
	s.wrote = true
	return func() { s.wrote = before }
}

// refusal: only a 4xx other than 403, 408 and 429 proves that a write was refused (a 403 has come back for a change that was applied).
func refusal(code int) bool {
	return code >= 400 && code < 500 && code != 403 && code != 408 && code != 429
}

// waErr is the error of a group write on the encrypted-chat socket. The cause stays matchable (errors.Is).
func (s *Session) waErr(err error, undo func()) error {
	var iq *whatsmeow.IQError
	if errors.As(err, &iq) && refusal(iq.Code) {
		undo()
		return fmt.Errorf("Meta refused it: %w", err)
	}
	return fmt.Errorf("%w: %w", ErrUnconfirmed, err)
}

// participantsErr reads the per-person answers of a member or admin change: refused only when every one of them plainly was.
func (s *Session) participantsErr(res []types.GroupParticipant, undo func()) error {
	if len(res) == 0 {
		return fmt.Errorf("%w: Meta's answer names nobody", ErrUnconfirmed)
	}
	refused, why := 0, ""
	for _, r := range res {
		if r.Error == 0 {
			continue
		}
		if refusal(r.Error) {
			refused++
		}
		why = fmt.Sprintf("Meta refused %s: code %d", r.JID.User, r.Error)
	}
	if why == "" {
		return nil
	}
	if refused == len(res) {
		undo()
		return errors.New(why)
	}
	return fmt.Errorf("%w: %s", ErrUnconfirmed, why)
}
