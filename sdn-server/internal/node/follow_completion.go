package node

// follow_completion.go: a followed lane's publications carry the producer's
// completion.
//
// A node that imports another node's publication lists it (list-published)
// from its own rows. The completion columns of that list (BATCH_COMPLETION,
// BATCH_REVISION, BATCH_TOTAL_RECORDS) come from the series tables, which
// only a producer's own publish path wrote: a follower listed every imported
// publication without them, and a reader that takes a snapshot only from a
// complete revision (the console's SDN-AP catalog reader) found none on it.
//
// What the producer signs does not carry a completion (see
// storage.RecordFollowedDatasetPublicationCompletion): the $PNM and the DPM
// are one window's. The producer states it in its own list-published reply.
// This node asks the producer it follows the lane from for that list, over
// the connection the two already hold, and records a stated revision only
// when the store's checks pass: the revision id is the hash of the windows
// listed under it, this store holds every one of them (each imported through
// its signed $PNM and DPM), and their records add up to the stated total.
//
// When it asks:
//   - after every publication it imports of the lane, at once and then at
//     short, growing waits for followCompletionQuickFor: the producer records
//     a revision only after it announced the revision's last window, so the
//     statement can be seconds behind the import, and a revision of several
//     windows is complete here only when the last one landed;
//   - with every stored-$PNM catch-up run, for each subscribed lane that
//     holds a row without a completion (after a restart, or when the
//     producer was not connected), waiting longer after each ask that
//     recorded nothing, up to followCompletionSlowMax;
//   - when a producer it follows connects (the producer may be the side that
//     dials, and may come back long after this node's start), once, a few
//     seconds after the connection.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	libp2pprotocol "github.com/libp2p/go-libp2p/core/protocol"

	"github.com/spacedatanetwork/sdn-server/internal/storage"
	"github.com/spacedatanetwork/sdn-server/internal/syncwire"
)

const (
	// followCompletionListRows and followCompletionListPages bound one read
	// of a producer's list of a lane.
	followCompletionListRows  = 1000
	followCompletionListPages = 64
	// followCompletionAskWait bounds one page of that read.
	followCompletionAskWait = 30 * time.Second
	// After an import the producer is asked at once, then after
	// followCompletionFirstWait, doubling up to followCompletionQuickMax,
	// for followCompletionQuickFor.
	followCompletionFirstWait = 2 * time.Second
	followCompletionQuickMax  = 30 * time.Second
	followCompletionQuickFor  = 15 * time.Minute
	// The catch-up's asks of a lane that recorded nothing wait longer each
	// time, up to followCompletionSlowMax.
	followCompletionSlowMax = time.Hour
	// A producer that connects is asked followCompletionConnectWait later.
	followCompletionConnectWait = 3 * time.Second
)

// followCompletionLane is one subscribed lane's asking state.
type followCompletionLane struct {
	mu sync.Mutex
	// running: a goroutine is asking after an import; fresh: another import
	// landed while it ran, so it starts its waits again.
	running, fresh bool
	// nextAsk and wait pace the catch-up's asks.
	nextAsk time.Time
	wait    time.Duration
	// said is what was already logged of the lane's stated revisions
	// (misstated, or waiting for windows), so each is logged once.
	said map[string]bool
}

// firstTime reports whether message was not said of the lane before.
func (l *followCompletionLane) firstTime(message string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.said[message] {
		return false
	}
	if l.said == nil || len(l.said) >= 64 {
		l.said = map[string]bool{}
	}
	l.said[message] = true
	return true
}

func (n *Node) followCompletionState(key FollowKey) *followCompletionLane {
	state, _ := n.followCompletions.LoadOrStore(key, &followCompletionLane{})
	return state.(*followCompletionLane)
}

// followedPublicationHeld is called when a publication of the lane from the
// peer landed in this store (imported, already imported, or its row
// registered): the producer is asked for the completion it states.
func (n *Node) followedPublicationHeld(from peer.ID, schema, providerID, sourceName string) {
	if n == nil || n.store == nil || n.host == nil || from == "" || from == n.host.ID() {
		return
	}
	if !n.subscribedFrom(from, schema, providerID, sourceName) {
		return
	}
	key := normalizeFollowKey(FollowKey{Schema: schema, ProviderID: providerID, SourceName: sourceName, Producer: from.String()})
	state := n.followCompletionState(key)
	state.mu.Lock()
	if state.running {
		state.fresh = true
		state.mu.Unlock()
		return
	}
	state.running = true
	state.mu.Unlock()
	n.wg.Add(1)
	go func() {
		defer n.wg.Done()
		runPeerIngress("follow-completion", from, func() { n.askCompletionAfterImport(from, key, state) })
		state.mu.Lock()
		state.running = false
		state.mu.Unlock()
	}()
}

func (n *Node) askCompletionAfterImport(from peer.ID, key FollowKey, state *followCompletionLane) {
	wait := followCompletionFirstWait
	deadline := time.Now().Add(followCompletionQuickFor)
	for {
		pending, err := n.takeProducerCompletion(n.ctx, from, key)
		if err != nil {
			log.Debugf("Completion of %s %s/%s from %s: %v", key.Schema, key.ProviderID, key.SourceName, from.ShortString(), err)
		}
		state.mu.Lock()
		if state.fresh {
			state.fresh = false
			pending, wait, deadline = true, followCompletionFirstWait, time.Now().Add(followCompletionQuickFor)
		}
		if !pending || time.Now().After(deadline) {
			// What is still open is the catch-up's, at its own pace.
			state.wait, state.nextAsk = 0, time.Time{}
			state.mu.Unlock()
			return
		}
		state.mu.Unlock()
		timer := time.NewTimer(wait)
		select {
		case <-n.ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		wait = min(wait*2, followCompletionQuickMax)
	}
}

// producerConnected is called when a peer connects: when this node follows
// lanes from it, they ask it for the completions it states, whatever their
// pace was while it was away.
func (n *Node) producerConnected(pid peer.ID) {
	if n == nil || n.store == nil || n.host == nil || n.follows == nil || pid == "" {
		return
	}
	if _, asking := n.followCompletionConnects.LoadOrStore(pid, struct{}{}); asking {
		return
	}
	go func() {
		defer n.followCompletionConnects.Delete(pid)
		defer recoverPeerIngress("follow-completion", pid, false, nil)
		followed := false
		for _, st := range n.follows.statusSnapshot() {
			if st.Producer == pid.String() && st.Refused == "" {
				followed = true
				break
			}
		}
		if !followed {
			return
		}
		timer := time.NewTimer(followCompletionConnectWait)
		select {
		case <-n.ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		n.askFollowedCompletionsOf(n.ctx, pid)
	}()
}

// askFollowedCompletions asks, for every subscribed lane that holds a
// publication row without a completion, the lane's producer for the
// completion it states. It runs with the stored-$PNM catch-up.
func (n *Node) askFollowedCompletions(ctx context.Context) {
	n.askFollowedCompletionsOf(ctx, "")
}

// askFollowedCompletionsInBackground runs askFollowedCompletions beside its
// caller, one run at a time.
func (n *Node) askFollowedCompletionsInBackground() {
	if n == nil || n.follows == nil || !n.followCompletionAsking.CompareAndSwap(false, true) {
		return
	}
	n.wg.Add(1)
	go func() {
		defer n.wg.Done()
		defer n.followCompletionAsking.Store(false)
		runPeerIngress("follow-completion", "", func() { n.askFollowedCompletions(n.ctx) })
	}()
}

// askFollowedCompletionsOf is askFollowedCompletions for the lanes followed
// from one producer, at once (only is that producer), or for every lane at
// its pace (only is "").
func (n *Node) askFollowedCompletionsOf(ctx context.Context, only peer.ID) {
	if n == nil || n.store == nil || n.host == nil || n.follows == nil {
		return
	}
	for _, st := range n.follows.statusSnapshot() {
		if ctx.Err() != nil {
			return
		}
		if st.Refused != "" || st.Retracted {
			continue
		}
		from, err := peer.Decode(st.Producer)
		if err != nil || from == n.host.ID() || (only != "" && from != only) {
			continue
		}
		key := normalizeFollowKey(st.FollowKey)
		state := n.followCompletionState(key)
		state.mu.Lock()
		skip := state.running || (only == "" && time.Now().Before(state.nextAsk))
		state.mu.Unlock()
		if skip {
			continue
		}
		pending, err := n.takeProducerCompletion(ctx, from, key)
		if err != nil {
			log.Debugf("Completion of %s %s/%s from %s: %v", key.Schema, key.ProviderID, key.SourceName, from.ShortString(), err)
		}
		state.mu.Lock()
		if pending {
			state.wait = min(max(state.wait*2, datasetPublicationCatchupInterval), followCompletionSlowMax)
			state.nextAsk = time.Now().Add(state.wait - time.Second)
		} else {
			state.wait, state.nextAsk = 0, time.Time{}
		}
		state.mu.Unlock()
	}
}

// followedRowsWithoutCompletion is the lane's publication rows in this store
// that no recorded revision names, keyed by followCompletionWindowKey.
func (n *Node) followedRowsWithoutCompletion(key FollowKey) (map[string]bool, error) {
	rows, err := n.store.ListDatasetShardPublications(storage.DatasetShardPublicationQuery{
		SchemaName:   key.Schema,
		ProviderID:   key.ProviderID,
		SourceName:   key.SourceName,
		QueryProfile: storage.DatasetPublicationQueryProfile,
	})
	if err != nil {
		return nil, err
	}
	open := map[string]bool{}
	for start := 0; start < len(rows); start += followCompletionListRows {
		page := rows[start:min(start+followCompletionListRows, len(rows))]
		completions, err := n.store.DatasetPublicationCompletions(page)
		if err != nil {
			return nil, err
		}
		for i, row := range page {
			if row.ProviderID != key.ProviderID || row.SourceName != key.SourceName || completions[i].State != "" {
				continue
			}
			open[followCompletionWindowKey(row.BatchID, row.Offset, row.RecordCount, row.ShardCID, row.IndexCID, row.ManifestCID)] = true
		}
	}
	return open, nil
}

func followCompletionWindowKey(batchID string, offset, records int, shardCID, indexCID, manifestCID string) string {
	return fmt.Sprintf("%s\x00%d\x00%d\x00%s\x00%s\x00%s", batchID, offset, records, shardCID, indexCID, manifestCID)
}

// takeProducerCompletion records the completions the producer states for
// the lane's rows this store holds without one. pending reports that rows
// are still without a completion afterwards (the producer has not stated
// one, could not be asked, or a window of the stated revision is not held
// yet).
func (n *Node) takeProducerCompletion(ctx context.Context, from peer.ID, key FollowKey) (pending bool, err error) {
	if !n.subscribedFrom(from, key.Schema, key.ProviderID, key.SourceName) {
		return false, nil
	}
	open, err := n.followedRowsWithoutCompletion(key)
	if err != nil {
		return false, fmt.Errorf("read this node's publication rows: %w", err)
	}
	if len(open) == 0 {
		return false, nil
	}
	segments, err := n.producerPublicationList(ctx, from, key)
	if err != nil {
		return true, err
	}
	type revisionKey struct{ batchID, revision string }
	type statedRevision struct {
		total   int64
		windows []storage.DatasetPublicationStatedWindow
		wanted  bool
		split   bool
	}
	revisions := map[revisionKey]*statedRevision{}
	var order []revisionKey
	for _, seg := range segments {
		if seg.SchemaName != key.Schema || seg.ProviderID != key.ProviderID || seg.SourceName != key.SourceName {
			continue
		}
		if seg.QueryProfile != "" && seg.QueryProfile != storage.DatasetPublicationQueryProfile {
			continue
		}
		if seg.BatchCompletion != "complete" || strings.TrimSpace(seg.BatchRevision) == "" {
			continue
		}
		id := revisionKey{seg.BatchID, strings.TrimSpace(seg.BatchRevision)}
		stated := revisions[id]
		if stated == nil {
			stated = &statedRevision{total: seg.BatchTotalRecords}
			revisions[id] = stated
			order = append(order, id)
		}
		if stated.total != seg.BatchTotalRecords {
			stated.split = true
		}
		stated.windows = append(stated.windows, storage.DatasetPublicationStatedWindow{
			Offset: int(seg.Offset), RecordCount: int(seg.RecordCount),
			ShardCID: seg.ShardCID, IndexCID: seg.IndexCID, ManifestCID: seg.ManifestCID,
		})
		if open[followCompletionWindowKey(seg.BatchID, int(seg.Offset), int(seg.RecordCount), seg.ShardCID, seg.IndexCID, seg.ManifestCID)] {
			stated.wanted = true
		}
	}
	lane := storage.DatasetPublicationLane{SchemaName: key.Schema, ProviderID: key.ProviderID, SourceName: key.SourceName}
	state := n.followCompletionState(key)
	completedBatch := false
	for _, id := range order {
		stated := revisions[id]
		if !stated.wanted {
			continue
		}
		var alreadyRecorded bool
		var recordErr error
		if stated.split {
			recordErr = fmt.Errorf("%w: its rows state different totals", storage.ErrDatasetPublicationCompletionMisstated)
		} else {
			alreadyRecorded, recordErr = n.store.RecordFollowedDatasetPublicationCompletion(lane, id.batchID, id.revision, stated.total, stated.windows)
		}
		switch {
		case recordErr == nil:
			if !alreadyRecorded && id.batchID != "" {
				completedBatch = true
			}
			for _, window := range stated.windows {
				delete(open, followCompletionWindowKey(id.batchID, window.Offset, window.RecordCount, window.ShardCID, window.IndexCID, window.ManifestCID))
			}
			log.Infof("Recorded the completion %s states for %s %s/%s batch %q: revision %s, %d record(s) in %d window(s), every window held",
				from.ShortString(), key.Schema, key.ProviderID, key.SourceName, id.batchID, id.revision, stated.total, len(stated.windows))
		case errors.Is(recordErr, storage.ErrDatasetPublicationWindowsNotHeld):
			// Said once for each state of a revision (how many windows it
			// still waits for).
			if state.firstTime(id.batchID + "\x00" + recordErr.Error()) {
				log.Infof("The completion %s states for %s %s/%s batch %q is not recorded yet: %v", from.ShortString(), key.Schema, key.ProviderID, key.SourceName, id.batchID, recordErr)
			}
		case errors.Is(recordErr, storage.ErrDatasetPublicationCompletionMisstated):
			// Said once for a revision: the statement does not change.
			if state.firstTime(id.batchID + "\x00" + recordErr.Error()) {
				log.Warnf("Not recording the completion %s states for %s %s/%s batch %q: %v", from.ShortString(), key.Schema, key.ProviderID, key.SourceName, id.batchID, recordErr)
			}
		default:
			if err == nil {
				err = recordErr
			}
			log.Warnf("Recording the completion %s states for %s %s/%s batch %q: %v", from.ShortString(), key.Schema, key.ProviderID, key.SourceName, id.batchID, recordErr)
		}
	}
	// Imports and the producer's completion arrive independently. An
	// import-time probe can legitimately find no complete batch. Recheck
	// once after recording every revision in this listing.
	if completedBatch {
		n.applyLaneRetention(key.Schema, key.ProviderID, key.SourceName, storage.RetainCandidate{}, nil)
		n.scheduleDatasetSupersede(key.Schema)
	}
	return len(open) > 0, err
}

// producerPublicationList reads the producer's list-published rows of the
// lane, over a connection the two nodes already hold: a producer that is not
// connected is asked again later, never dialed from here.
func (n *Node) producerPublicationList(ctx context.Context, from peer.ID, key FollowKey) ([]syncwire.Segment, error) {
	if n.host.Network().Connectedness(from) != network.Connected {
		return nil, fmt.Errorf("producer %s is not connected", from.ShortString())
	}
	var out []syncwire.Segment
	cursor := ""
	for page := 0; page < followCompletionListPages; page++ {
		segments, next, err := n.producerPublicationPage(ctx, from, key, cursor)
		if err != nil {
			return nil, err
		}
		out = append(out, segments...)
		if next == "" || len(segments) == 0 {
			return out, nil
		}
		cursor = next
	}
	return nil, fmt.Errorf("producer %s lists more than %d pages of %s %s/%s", from.ShortString(), followCompletionListPages, key.Schema, key.ProviderID, key.SourceName)
}

func (n *Node) producerPublicationPage(ctx context.Context, from peer.ID, key FollowKey, cursor string) ([]syncwire.Segment, string, error) {
	ctx, cancel := context.WithTimeout(ctx, followCompletionAskWait)
	defer cancel()
	stream, err := n.host.NewStream(ctx, from, libp2pprotocol.ID(syncwire.ProtocolID(syncwire.OpListPublished)))
	if err != nil {
		return nil, "", fmt.Errorf("open list-published stream to %s: %w", from.ShortString(), err)
	}
	defer stream.Close()
	stop := context.AfterFunc(ctx, func() { _ = stream.Reset() })
	defer stop()
	_ = stream.SetDeadline(time.Now().Add(followCompletionAskWait))
	if err := syncwire.Request(stream, syncwire.QRPFields{
		SchemaName: key.Schema, ProviderID: key.ProviderID, SourceName: key.SourceName,
		Limit: followCompletionListRows, Cursor: cursor,
	}); err != nil {
		_ = stream.Reset()
		return nil, "", fmt.Errorf("write list-published request: %w", err)
	}
	_ = stream.CloseWrite()
	reply, _, err := syncwire.ReadPage(stream)
	if err != nil {
		return nil, "", fmt.Errorf("list-published reply from %s: %w", from.ShortString(), err)
	}
	segments, err := syncwire.Segments(reply)
	if err != nil {
		return nil, "", fmt.Errorf("list-published reply from %s: %w", from.ShortString(), err)
	}
	return segments, string(reply.NEXT_CURSOR()), nil
}
