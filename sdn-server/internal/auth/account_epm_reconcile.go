package auth

// THE FLEET LAW (owner 2026-08-28):
//
//	"All SDN nodes need to be able to pin all the EPMs that are created by
//	 accounts tied to them"
//
// A pin that was made once is not a pin that HOLDS. Stores are compacted, pin
// ledgers are rebuilt, blockstores are garbage-collected, databases are
// restored from a backup taken before the last publish, and a node that was
// offline when an account published catches up on boot. So the binding — not
// the pin — is the durable fact, and this reconciler is what makes the pin
// follow it: at boot (after the store is ready) and every six hours, every
// persisted account→epm_cid binding is checked, and anything missing is
// re-stored and re-pinned from the record bytes the node kept.
//
// It logs a WARN naming any CID it cannot satisfy. A node that cannot hold one
// of its own accounts' identities says so, by CID, rather than quietly serving
// a dangling reference.
//
// It also signs again, once, an EPM this node signed for an account before
// details were encrypted (stack #4030), and lets go of the old one.

import (
	"context"
	"strings"
	"time"

	"github.com/spacedatanetwork/sdn-server/internal/epm"
)

// accountEPMReconcileInterval is the every-six-hours cadence of the fleet law.
const accountEPMReconcileInterval = 6 * time.Hour

// AccountEPMReconciler re-pins the EPMs of every account tied to this node.
type AccountEPMReconciler struct {
	users *UserStore
	epms  AccountEPMs
	store AccountEPMStore
}

// NewAccountEPMReconciler builds the reconciler. A nil user store or an unbound
// record lane yields nil: a node with no account lane has nothing to reconcile,
// and saying so with a nil is cheaper than a goroutine that wakes every six
// hours to do nothing.
func NewAccountEPMReconciler(users *UserStore, epms AccountEPMs, store AccountEPMStore) *AccountEPMReconciler {
	if users == nil || epms == nil || store == nil {
		return nil
	}
	return &AccountEPMReconciler{users: users, epms: epms, store: store}
}

// AccountEPMReconcileResult reports one pass, for logs and for tests.
type AccountEPMReconcileResult struct {
	Checked     int
	Repinned    int
	Unsatisfied []string
}

// Run makes one pass over every persisted binding.
func (r *AccountEPMReconciler) Run(ctx context.Context) AccountEPMReconcileResult {
	var result AccountEPMReconcileResult
	if r == nil {
		return result
	}
	bindings, err := r.users.ListAccountEPMBindings()
	if err != nil {
		log.Warnf("Account EPM pin reconciler could not list bindings: %v", err)
		return result
	}
	for _, binding := range bindings {
		if ctx.Err() != nil {
			return result
		}
		result.Checked++
		r.reconcile(ctx, binding.XPub, &result)
	}
	return result
}

// reconcile checks what an account is bound to now, which may be newer than
// the list this pass goes by.
func (r *AccountEPMReconciler) reconcile(ctx context.Context, xpub string, result *AccountEPMReconcileResult) {
	defer r.users.lockAccountEPM(xpub)()
	binding, ok, err := r.users.AccountEPM(xpub)
	if err != nil {
		log.Warnf("Account EPM pin reconciler could not read a binding: %v", err)
		return
	}
	if !ok {
		return
	}
	if done, err := r.encrypt(ctx, binding); err != nil {
		log.Warnf("Account EPM %s is not encrypted yet: %v", binding.CID, err)
	} else if done {
		return
	}
	pinned, err := r.store.AccountEPMPinned(ctx, binding.CID, binding.EPMData)
	if err != nil {
		log.Warnf("Account EPM pin reconciler could not check %s: %v", binding.CID, err)
		result.Unsatisfied = append(result.Unsatisfied, binding.CID)
		return
	}
	if pinned {
		return
	}

	// The bytes are the authority: re-store them and the store recomputes
	// the same content identifier, so a re-pin can never silently file the
	// record under a different CID.
	cid, err := r.store.StoreAccountEPM(ctx, binding.SigningPubKeyHex, binding.EPMData)
	if err != nil {
		log.Warnf("Account EPM pin reconciler could not re-pin %s: %v", binding.CID, err)
		result.Unsatisfied = append(result.Unsatisfied, binding.CID)
		return
	}
	if !strings.EqualFold(strings.TrimSpace(cid), binding.CID) {
		// A different CID means the persisted bytes are not the bytes the
		// binding names. Record the new one so the next pass converges,
		// and name the old one: it is no longer held by anything.
		log.Warnf("Account EPM pin reconciler re-stored %s but the record now hashes to %s", binding.CID, cid)
		if err := r.users.SaveAccountEPM(binding.XPub, binding.EPMData, cid); err != nil {
			log.Warnf("Account EPM pin reconciler could not rebind %s: %v", binding.CID, err)
		}
		result.Unsatisfied = append(result.Unsatisfied, binding.CID)
		return
	}
	result.Repinned++
	log.Infof("Account EPM pin reconciler re-pinned %s", cid)
}

// encrypt signs again an EPM this node signed for an account before it kept
// who reads one, with the details encrypted. It reports whether it did.
func (r *AccountEPMReconciler) encrypt(ctx context.Context, binding AccountEPMBinding) (bool, error) {
	if epm.IsOwnEPM(binding.EPMData) {
		return false, nil
	}
	subject := binding.subject()
	open, _, listed, err := r.epms.OpenAccountEPM(binding.EPMData, subject)
	if err != nil || listed {
		return false, err
	}
	profile, err := epm.DecodeProfileEPM(open)
	if err != nil {
		return false, err
	}
	if profile.PhotoDataURL == "" {
		profile.PhotoDataURL = binding.PhotoDataURL
	}
	record, err := r.epms.IssueAccountEPM(profile, subject, epm.Sharing{})
	if err != nil {
		return false, err
	}
	cid, err := r.store.StoreAccountEPM(ctx, binding.SigningPubKeyHex, record)
	if err != nil {
		return false, err
	}
	if err := r.users.SaveAccountEPM(binding.XPub, record, cid); err != nil {
		return false, err
	}
	dropIssuedEPM(ctx, r.store, binding, cid)
	log.Infof("Account EPM %s is encrypted now, as %s", binding.CID, cid)
	return true, r.epms.SaveAccountSharing(subject, epm.Sharing{})
}

// Start runs one pass immediately, then one every six hours until ctx is done.
// The caller owns the context, so shutdown is a cancel: the ticker stops, the
// in-flight pass returns at its next binding, and the goroutine exits.
func (r *AccountEPMReconciler) Start(ctx context.Context) {
	if r == nil {
		return
	}
	go func() {
		result := r.Run(ctx)
		if result.Checked > 0 {
			log.Infof("Account EPM pin reconciler: %d binding(s) checked, %d re-pinned, %d unsatisfied",
				result.Checked, result.Repinned, len(result.Unsatisfied))
		}
		ticker := time.NewTicker(accountEPMReconcileInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				r.Run(ctx)
			}
		}
	}()
}
