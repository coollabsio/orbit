package collab

import (
	"testing"

	ygo "github.com/Deln0r/ygo"

	"github.com/coollabsio/orbit/server/internal/collab/doc"
)

// TestUpdateTooDeepCountsPendingItems checks that the depth check sees what the room document holds back for a
// missing dependency: the update that brings the dependency integrates it at once.
func TestUpdateTooDeepCountsPendingItems(t *testing.T) {
	writer := doc.NewDoc(1)
	var captured []byte
	stop := writer.OnUpdate(func(update []byte, _ any) { captured = update })
	defer stop()
	nest := func(parent *ygo.XmlElement, levels int) ([]byte, *ygo.XmlElement) {
		txn := writer.WriteTxn()
		if parent == nil {
			parent = ygo.XmlFragmentIn(txn, doc.Fragment).InsertXmlElement(txn, 0, "blockGroup")
		}
		for range levels {
			parent = parent.InsertXmlElement(txn, 0, "blockGroup")
		}
		txn.Commit()
		return captured, parent
	}
	half := doc.MaxXMLDepth/2 + 10
	outer, inner := nest(nil, half)
	deeper, _ := nest(inner, half)

	st := &roomState{doc: doc.NewDoc(0)}
	if deep, err := updateTooDeep(st, outer); err != nil || deep {
		t.Fatalf("outer half alone: deep %v, err %v", deep, err)
	}
	if err := ygo.ApplyUpdate(st.doc, deeper); err != nil {
		t.Fatal(err)
	}
	if !ygo.HasPending(st.doc) {
		t.Fatal("the inner half did not wait for the outer half")
	}
	if deep, err := updateTooDeep(st, outer); err != nil || !deep {
		t.Fatalf("outer half with the pending inner half: deep %v, err %v, want too deep", deep, err)
	}
}

// TestUpdateTooDeepCountsIntegratedAncestors checks that the depth check sees the integrated part of an update
// whose other part waits: the bridge that frees the waiting part nests it under the integrated part.
func TestUpdateTooDeepCountsIntegratedAncestors(t *testing.T) {
	writer := doc.NewDoc(1)
	var captured []byte
	stop := writer.OnUpdate(func(update []byte, _ any) { captured = update })
	defer stop()
	nest := func(parent *ygo.XmlElement, levels int) ([]byte, *ygo.XmlElement) {
		txn := writer.WriteTxn()
		if parent == nil {
			parent = ygo.XmlFragmentIn(txn, doc.Fragment).InsertXmlElement(txn, 0, "blockGroup")
		}
		for range levels {
			parent = parent.InsertXmlElement(txn, 0, "blockGroup")
		}
		txn.Commit()
		return captured, parent
	}
	half := doc.MaxXMLDepth/2 + 10
	outer, tip := nest(nil, half)
	bridge, bridgeTip := nest(tip, 1)
	inner, _ := nest(bridgeTip, half)
	first, err := ygo.MergeUpdates([][]byte{outer, inner})
	if err != nil {
		t.Fatal(err)
	}

	st := &roomState{doc: doc.NewDoc(0)}
	if deep, err := updateTooDeep(st, first); err != nil || deep {
		t.Fatalf("outer and inner halves without the bridge: deep %v, err %v", deep, err)
	}
	if err := ygo.ApplyUpdate(st.doc, first); err != nil {
		t.Fatal(err)
	}
	if !ygo.HasPending(st.doc) {
		t.Fatal("the inner half did not wait for the bridge")
	}
	if deep, err := updateTooDeep(st, bridge); err != nil || !deep {
		t.Fatalf("bridge under the integrated outer half: deep %v, err %v, want too deep", deep, err)
	}
}

// TestSyncMissingDropsIntegratedBytes checks that missingBytes falls to 0 when a later update (here, as from
// another server) brings the missing dependency: a stale value would keep refusing client updates near the cap.
func TestSyncMissingDropsIntegratedBytes(t *testing.T) {
	writer := doc.NewDoc(1)
	var updates [][]byte
	stop := writer.OnUpdate(func(update []byte, _ any) { updates = append(updates, update) })
	defer stop()
	for range 2 {
		txn := writer.WriteTxn()
		ygo.XmlFragmentIn(txn, doc.Fragment).InsertXmlElement(txn, 0, "paragraph")
		txn.Commit()
	}

	h, r, st := &Hub{}, &room{}, newRoomState()
	if err := applyUpdate(st.doc, updates[1]); err != nil {
		t.Fatal(err)
	}
	h.syncMissing(r, st)
	if st.missingBytes == 0 || r.approxBytes.Load() == 0 {
		t.Fatalf("second update alone: missingBytes %d, approxBytes %d, want both > 0", st.missingBytes, r.approxBytes.Load())
	}
	if err := applyUpdate(st.doc, updates[0]); err != nil {
		t.Fatal(err)
	}
	h.syncMissing(r, st)
	if st.missingBytes != 0 {
		t.Fatalf("after the dependency: missingBytes %d, want 0", st.missingBytes)
	}
}
