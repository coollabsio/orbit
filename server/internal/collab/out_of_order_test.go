package collab

import (
	"bytes"
	"fmt"
	"math/rand/v2"
	"testing"

	ygo "github.com/Deln0r/ygo"

	"github.com/coollabsio/orbit/server/internal/collab/doc"
)

// TestOutOfOrderUpdatesIntegrate checks that the room document integrates every update when they arrive in another
// order than they were made: relayed from another server, or queued by a client that reconnects. yrs 0.28 kept
// some of them pending forever (issue #196).
func TestOutOfOrderUpdatesIntegrate(t *testing.T) {
	for seed := uint64(1); seed <= 20; seed++ {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			log, reference := concurrentEditLog(seed)
			orders := map[string][][]byte{"reversed": reversed(log), "shuffled": shuffled(log, seed)}
			for name, order := range orders {
				d := ygo.NewDoc()
				waited := false
				for _, update := range order[:len(order)-1] {
					if err := ygo.ApplyUpdate(d, update); err != nil {
						t.Fatalf("%s: apply: %v", name, err)
					}
					waited = waited || ygo.HasPending(d)
				}
				if !waited {
					t.Fatalf("%s: no update waited for a dependency, so the order tests nothing", name)
				}
				if err := ygo.ApplyUpdate(d, order[len(order)-1]); err != nil {
					t.Fatalf("%s: apply: %v", name, err)
				}
				if ygo.HasPending(d) {
					t.Fatalf("%s: %d updates arrived, but some stay pending", name, len(order))
				}
				if got, want := pageContent(d), pageContent(reference); got != want {
					t.Fatalf("%s: content differs\n got: %s\nwant: %s", name, got, want)
				}
				if !bytes.Equal(ygo.EncodeStateVector(d), ygo.EncodeStateVector(reference)) {
					t.Fatalf("%s: state vector differs", name)
				}
			}
		})
	}
}

// concurrentEditLog makes the updates of three clients that edit one page at the same time and sometimes sync with
// each other, so that later updates depend on items of other clients. It returns the updates in the order they were
// made and a document that holds all of them.
func concurrentEditLog(seed uint64) ([][]byte, *ygo.Doc) {
	rng := rand.New(rand.NewPCG(seed, 196))
	clients := make([]*ygo.Doc, 3)
	seen := make([]int, len(clients))
	for i := range clients {
		clients[i] = ygo.NewDocWithOptions(ygo.Options{ClientID: uint64(i + 1)})
	}
	var log [][]byte
	for step := 0; step < 300; step++ {
		i := rng.IntN(len(clients))
		c := clients[i]
		if rng.IntN(5) == 0 {
			for _, update := range log[seen[i]:] {
				_ = ygo.ApplyUpdate(c, update)
			}
			seen[i] = len(log)
			continue
		}
		var delta []byte
		stop := c.OnUpdate(func(update []byte, _ any) { delta = update })
		txn := c.WriteTxn()
		body := ygo.TextIn(txn, "body")
		if n := body.Length(); n > 0 && rng.IntN(3) == 0 {
			at := rng.Uint64N(n)
			_ = body.Delete(txn, at, min(n-at, 1+rng.Uint64N(4)))
		} else {
			_ = body.Insert(txn, rng.Uint64N(body.Length()+1), fmt.Sprintf("c%d-%d ", i, step))
		}
		if rng.IntN(4) == 0 {
			doc.ReconcileBlocks(txn, ygo.XmlFragmentIn(txn, doc.Fragment), paragraph(fmt.Sprintf("c%d step %d", i, step)))
		}
		txn.Commit()
		stop()
		if delta != nil {
			log = append(log, delta)
		}
	}
	reference := ygo.NewDoc()
	for _, update := range log {
		_ = ygo.ApplyUpdate(reference, update)
	}
	return log, reference
}

func pageContent(d *ygo.Doc) string {
	body := ygo.NewText(d, "body")
	return body.String() + "\n" + text(d)
}

func reversed(log [][]byte) [][]byte {
	out := make([][]byte, len(log))
	for i, update := range log {
		out[len(log)-1-i] = update
	}
	return out
}

func shuffled(log [][]byte, seed uint64) [][]byte {
	out := append([][]byte{}, log...)
	rand.New(rand.NewPCG(seed, 0)).Shuffle(len(out), func(i, j int) { out[i], out[j] = out[j], out[i] })
	return out
}
