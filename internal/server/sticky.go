package server

import "container/list"

const maxStickyAccounts = 8192

type stickyEntry struct {
	affinity  string
	account   string // Preferred immediately, including while the first request is in flight.
	inflight  int    // Attempts on this generation that can confirm the binding.
	confirmed string // Last successful owner, retained while a migration is pending.
	at        int64  // Last success on the confirmed owner.
}

type stickyUse uint8

const (
	stickyNew stickyUse = iota + 1
	stickyReuse
	stickyBorrow
	stickyMigrate
)

type stickyReservation struct {
	entry *stickyEntry
	use   stickyUse
}

// Guarded by App.mu. The entry pointer identifies a generation, even if a
// session returns to an account it used before.
type stickyAccounts struct {
	entries map[string]*list.Element
	order   list.List
}

func (s *stickyAccounts) current(affinity string, minutes float64, now int64) *stickyEntry {
	e := s.entries[affinity]
	if minutes <= 0 || e == nil {
		return nil
	}
	entry := e.Value.(*stickyEntry)
	if entry.inflight == 0 && float64(now-entry.at) > minutes*60000 {
		s.remove(e)
		return nil
	}
	return entry
}

// Called in the same critical section as slot allocation. A borrower records
// which generation it saw but holds no reference that can keep it alive.
func (s *stickyAccounts) reserve(affinity, account string, current *stickyEntry, migrate bool) stickyReservation {
	if current != nil {
		if current.account == account {
			current.inflight++
			return stickyReservation{current, stickyReuse}
		}
		if !migrate {
			return stickyReservation{current, stickyBorrow}
		}
	}
	entry := &stickyEntry{affinity: affinity, account: account, inflight: 1}
	if current != nil {
		entry.confirmed, entry.at = current.confirmed, current.at
		s.entries[affinity].Value = entry
		return stickyReservation{entry, stickyMigrate}
	}
	if s.entries == nil {
		s.entries = make(map[string]*list.Element)
	}
	if s.order.Len() == maxStickyAccounts {
		s.remove(s.order.Back())
	}
	// Unconfirmed sessions are evicted before successful ones.
	s.entries[affinity] = s.order.PushBack(entry)
	return stickyReservation{entry, stickyNew}
}

func (s *stickyAccounts) finish(r stickyReservation, success bool, now int64) {
	entry := r.entry
	if entry == nil || r.use == stickyBorrow {
		return
	}
	e := s.entries[entry.affinity]
	if e == nil || e.Value != entry {
		return
	}
	entry.inflight--
	if success {
		entry.confirmed, entry.at = entry.account, now
		s.order.MoveToFront(e)
	} else if entry.inflight == 0 && entry.account != entry.confirmed {
		if entry.confirmed == "" {
			s.remove(e)
		} else {
			// All replacement attempts failed. Restore the last confirmed owner
			// without renewing its TTL or reviving its former generation.
			e.Value = &stickyEntry{affinity: entry.affinity, account: entry.confirmed, confirmed: entry.confirmed, at: entry.at}
		}
	}
}

func (s *stickyAccounts) remove(e *list.Element) {
	delete(s.entries, e.Value.(*stickyEntry).affinity)
	s.order.Remove(e)
}
