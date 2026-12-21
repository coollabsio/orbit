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
