package chat_test

// search_unified_test.go: the store functions of ⌘K (ranked messages, conversations, channel names) and the
// relevant order of the chat search.

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"testing"

	"github.com/coollabsio/orbit/server/internal/chat"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/searchtext"
	"github.com/coollabsio/orbit/server/internal/searchindex"
)

func hitIDs(found searchindex.Found[chat.SearchHitRecord]) []string {
	out := []string{}
	for _, ranked := range found.Items {
		out = append(out, ranked.Item.Message.ID.String())
	}
	return out
}

func TestSearchMessagesRankedFindsReadableMessagesBestFirst(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, owner := newWorld(t, database)
		ada, bob := w.join("ada", "member"), w.join("bob", "member")
		general := a2General(owner)
		secret := owner.channel("secret", "private", ada)
		weak := owner.send(general, "One rocket in a long message about many other things entirely")["id"].(string)
		strong := ada.send(general, "rocket rocket rocket")["id"].(string)
		hidden := owner.send(secret, "rocket budget")["id"].(string)
		store := chat.NewStore(database)
		ctx := context.Background()
		query := searchtext.Parse("rocket", nil)

		found, err := store.SearchMessagesRanked(ctx, w.workspace, bob.id, query, nil, searchtext.ModeAll, false, 10)
		if err != nil {
			t.Fatal(err)
		}
		a2Equal(t, "bob's hits", hitIDs(found), []string{strong, weak})
		a2Equal(t, "total", found.Total, 2)
		a2Equal(t, "ranges", found.Items[0].Item.Ranges, [][2]uint32{{0, 6}, {7, 13}, {14, 20}})
		a2Equal(t, "conversation", found.Items[0].Item.ConversationID.String(), general)

		found, err = store.SearchMessagesRanked(ctx, w.workspace, ada.id, query, nil, searchtext.ModeAll, false, 10)
		if err != nil {
			t.Fatal(err)
		}
		a2Equal(t, "ada's total", found.Total, 3)
		a2Equal(t, "ada sees the secret", len(hitIDs(found)), 3)
		found, err = store.SearchMessagesRanked(ctx, w.workspace, ada.id, query, nil, searchtext.ModeAll, false, 1)
		if err != nil {
			t.Fatal(err)
		}
		a2Equal(t, "limit", len(found.Items), 1)

		// Filters: in:, from: (and no words with a filter: the newest that pass it).
		secretID := id.MustParse(secret)
		filters := &searchindex.Filters{Conversations: []id.ID{secretID}}
		found, err = store.SearchMessagesRanked(ctx, w.workspace, ada.id, query, filters, searchtext.ModeAll, false, 10)
		if err != nil {
			t.Fatal(err)
		}
		a2Equal(t, "in:", hitIDs(found), []string{hidden})
		filters = &searchindex.Filters{Authors: []id.ID{ada.id}}
		found, err = store.SearchMessagesRanked(ctx, w.workspace, ada.id, searchtext.Parse("", nil), filters,
			searchtext.ModeAll, false, 10)
		if err != nil {
			t.Fatal(err)
		}
		a2Equal(t, "from: without words", hitIDs(found), []string{strong})
		found, err = store.SearchMessagesRanked(ctx, w.workspace, ada.id, searchtext.Parse("", nil), nil,
			searchtext.ModeAll, false, 10)
		if err != nil {
			t.Fatal(err)
		}
		a2Equal(t, "nothing to search", len(found.Items), 0)

		// Any word.
		found, err = store.SearchMessagesRanked(ctx, w.workspace, bob.id, searchtext.Parse("budget entirely", nil),
			nil, searchtext.ModeAny, false, 10)
		if err != nil {
			t.Fatal(err)
		}
		a2Equal(t, "any word", hitIDs(found), []string{weak})

		// An outsider is not found.
		outsider := id.New()
		if _, err := store.SearchMessagesRanked(ctx, w.workspace, outsider, query, nil, searchtext.ModeAll, false,
			10); !errors.Is(err, chat.ErrNotFound) {
			t.Fatalf("outsider: %v", err)
		}

		// Until the index is filled, the older search answers a plain query and nothing with a filter.
		a2Exec(t, database, "UPDATE search_fill SET done = 0 WHERE source = 'chat'")
		found, err = store.SearchMessagesRanked(ctx, w.workspace, bob.id, query, nil, searchtext.ModeAll, false, 10)
		if err != nil {
			t.Fatal(err)
		}
		a2Equal(t, "legacy hits", len(found.Items), 2)
		found, err = store.SearchMessagesRanked(ctx, w.workspace, ada.id, query,
			&searchindex.Filters{Conversations: []id.ID{secretID}}, searchtext.ModeAll, false, 10)
		if err != nil {
			t.Fatal(err)
		}
		a2Equal(t, "legacy with a filter", len(found.Items), 0)
	})
}

func TestChatSearchRelevantIsOnePageBestFirst(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, owner := newWorld(t, database)
		general := a2General(owner)
		strong := owner.send(general, "comet comet comet")["id"].(string)
		weak := owner.send(general, "A comet and a long sentence about many other things that are not it")["id"].(string)
		_ = w
		hits := func(page map[string]any) []string {
			out := []string{}
			for _, hit := range page["items"].([]any) {
				out = append(out, a2At(hit, "message", "id").(string))
			}
			return out
		}
		page := owner.must(http.StatusOK, "GET", "/chat/search?query=comet", nil)
		a2Equal(t, "newest first", hits(page), []string{weak, strong})
		page = owner.must(http.StatusOK, "GET", "/chat/search?query=comet&relevant=true", nil)
		a2Equal(t, "most relevant first", hits(page), []string{strong, weak})
		a2Equal(t, "no cursor", page["cursor"], nil)

		// Until the index is filled, the older search orders by relevance too.
		a2Exec(t, database, "UPDATE search_fill SET done = 0 WHERE source = 'chat'")
		page = owner.must(http.StatusOK, "GET", "/chat/search?query=comet", nil)
		a2Equal(t, "legacy newest first", hits(page), []string{weak, strong})
		page = owner.must(http.StatusOK, "GET", "/chat/search?query=comet&relevant=true", nil)
		a2Equal(t, "legacy most relevant first", hits(page), []string{strong, weak})
		a2Equal(t, "legacy no cursor", page["cursor"], nil)
	})
}

func TestChatSearchRelevantScoresEveryCandidateBeforeThePage(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, owner := newWorld(t, database)
		_ = w
		general := a2General(owner)
		exact := owner.send(general, "One rocket in a long message about many other things entirely")["id"].(string)
		// more word-form matches than a page holds, each ranked higher by the index
		for i := 0; i < 25; i++ {
			owner.send(general, "rockets rockets rockets "+strconv.Itoa(i))
		}
		page := owner.must(http.StatusOK, "GET", "/chat/search?query=rocket&relevant=true", nil)
		items := page["items"].([]any)
		a2Equal(t, "one page", len(items), 20)
		a2Equal(t, "the exact word first", a2At(items[0], "message", "id").(string), exact)
	})
}

func TestChatSearchRelevantWithoutWordsKeepsPaging(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, owner := newWorld(t, database)
		_ = w
		general := a2General(owner)
		for i := 0; i < 21; i++ {
			owner.send(general, "message "+strconv.Itoa(i))
		}
		path := "/chat/search?conversation_id=" + general + "&relevant=true"
		page := owner.must(http.StatusOK, "GET", path, nil)
		a2Equal(t, "first page", len(page["items"].([]any)), 20)
		cursor, _ := page["cursor"].(string)
		if cursor == "" {
			t.Fatal("a filter without words pages newest first, with a cursor")
		}
		page = owner.must(http.StatusOK, "GET", path+"&cursor="+cursor, nil)
		a2Equal(t, "second page", len(page["items"].([]any)), 1)
	})
}

func TestSearchConversationsByNameTopicAndDmMembers(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, owner := newWorld(t, database)
		ada, bob := w.join("ada", "member"), w.join("bob", "member")
		launch := owner.channel("launch-room", "public")
		secret := owner.channel("launch-secret", "private", ada)
		old := owner.channel("launch-old", "public")
		owner.must(http.StatusOK, "POST", "/chat/conversations/"+old+"/archive", nil)
		dm := ada.dm(bob)
		store := chat.NewStore(database)
		ctx := context.Background()
		names := func(found searchindex.Found[chat.ConversationHit]) map[string]bool {
			out := map[string]bool{}
			for _, ranked := range found.Items {
				out[ranked.Item.ID.String()] = true
			}
			return out
		}

		found, err := store.SearchConversations(ctx, w.workspace, bob.id, searchtext.Parse("launch", nil),
			searchtext.ModeAll, false, 10)
		if err != nil {
			t.Fatal(err)
		}
		a2Equal(t, "bob's channels", names(found), map[string]bool{launch: true})
		found, err = store.SearchConversations(ctx, w.workspace, ada.id, searchtext.Parse("launch", nil),
			searchtext.ModeAll, false, 10)
		if err != nil {
			t.Fatal(err)
		}
		a2Equal(t, "ada's channels", names(found), map[string]bool{launch: true, secret: true})

		// A DM by the other member's name.
		found, err = store.SearchConversations(ctx, w.workspace, ada.id, searchtext.Parse("bob", nil),
			searchtext.ModeAll, false, 10)
		if err != nil {
			t.Fatal(err)
		}
		a2Equal(t, "dm", names(found), map[string]bool{dm: true})
		hit := found.Items[0].Item
		a2Equal(t, "dm kind", hit.ConversationKind, "dm")
		a2Equal(t, "dm members", hit.MemberIDs, []id.ID{bob.id})
		a2Equal(t, "dm names", hit.MemberNames, []string{"bob@example.com"})

		// Recent items: only what the caller may open.
		items, err := store.ConversationsByIDs(ctx, w.workspace, bob.id,
			[]id.ID{id.MustParse(launch), id.MustParse(secret), id.MustParse(old), id.MustParse(dm)})
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]bool{}
		for _, item := range items {
			got[item.ID.String()] = true
			if item.MemberIDs == nil || item.MemberNames == nil {
				t.Fatalf("nil members: %+v", item)
			}
		}
		a2Equal(t, "by ids", got, map[string]bool{launch: true, dm: true})

		if _, err := store.SearchConversations(ctx, w.workspace, id.New(), searchtext.Parse("launch", nil),
			searchtext.ModeAll, false, 10); !errors.Is(err, chat.ErrNotFound) {
			t.Fatalf("outsider: %v", err)
		}
	})
}

func TestChannelsNamedByPrefix(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, owner := newWorld(t, database)
		ada, bob := w.join("ada", "member"), w.join("bob", "member")
		owner.channel("design", "public")
		owner.channel("dev_ops", "private", ada)
		owner.channel("devices", "public")
		ada.dm(bob)
		store := chat.NewStore(database)
		ctx := context.Background()

		names, err := store.ChannelsNamed(ctx, w.workspace, bob.id, "de", 10)
		if err != nil {
			t.Fatal(err)
		}
		a2Equal(t, "bob", names, []string{"design", "devices"})
		names, err = store.ChannelsNamed(ctx, w.workspace, ada.id, "dev_", 10)
		if err != nil {
			t.Fatal(err)
		}
		a2Equal(t, "an underscore is no wildcard", names, []string{"dev_ops"})
		names, err = store.ChannelsNamed(ctx, w.workspace, ada.id, "de", 1)
		if err != nil {
			t.Fatal(err)
		}
		a2Equal(t, "limit", names, []string{"design"})
		names, err = store.ChannelsNamed(ctx, w.workspace, ada.id, "zz", 10)
		if err != nil {
			t.Fatal(err)
		}
		a2Equal(t, "none", names, []string{})
		if _, err := store.ChannelsNamed(ctx, w.workspace, id.New(), "de", 10); !errors.Is(err, chat.ErrNotFound) {
			t.Fatalf("outsider: %v", err)
		}
	})
}

func TestChannelIDsNamedSkipsChannelsTheCallerCannotOpen(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, owner := newWorld(t, database)
		ada, bob := w.join("ada", "member"), w.join("bob", "member")
		ops := owner.channel("ops", "private", ada)
		opsHelp := owner.channel("ops-help", "public")
		owner.channel("design", "public")
		store := chat.NewStore(database)
		ctx := context.Background()
		names := func(ids []id.ID) []string {
			out := []string{}
			for _, value := range ids {
				out = append(out, value.String())
			}
			return out
		}

		got, err := store.ChannelIDsNamed(ctx, w.workspace, ada.id, "ops")
		if err != nil {
			t.Fatal(err)
		}
		a2Equal(t, "a member: the exact name wins", names(got), []string{ops})
		got, err = store.ChannelIDsNamed(ctx, w.workspace, bob.id, "ops")
		if err != nil {
			t.Fatal(err)
		}
		a2Equal(t, "not a member: the prefix match", names(got), []string{opsHelp})
		got, err = store.ChannelIDsNamed(ctx, w.workspace, id.New(), "ops")
		if err != nil {
			t.Fatal(err)
		}
		a2Equal(t, "an outsider", names(got), []string{})
	})
}

// Orbit's answers are not the asker's words: from: a member leaves them out, in both searches.
func TestSearchFromAMemberLeavesOutOrbitsAnswers(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, _ := newWorld(t, database)
		ada := w.join("ada", "member")
		store := chat.NewStore(database)
		ctx := context.Background()
		channel := ada.channel("plans", "private")
		root := ada.send(channel, "<!orbit> rocket status?")["id"].(string)
		if _, err := chat.Publish(ctx, store, w.workspace, chat.AssistantSenderID,
			func(ctx context.Context) (*chat.Written[chat.MessageRecord], error) {
				return store.PostAsAssistant(ctx, chat.AssistantPost{WorkspaceID: w.workspace, ConversationID: id.MustParse(channel),
					ThreadRootID: new(id.MustParse(root)), AskerID: ada.id, Body: "The rocket ships Friday."})
			}); err != nil {
			t.Fatal(err)
		}
		filters := &searchindex.Filters{Authors: []id.ID{ada.id}}
		found, err := store.SearchMessagesRanked(ctx, w.workspace, ada.id, searchtext.Parse("rocket", nil), filters,
			searchtext.ModeAll, false, 10)
		if err != nil {
			t.Fatal(err)
		}
		a2Equal(t, "ranked from:", hitIDs(found), []string{root})
		page, err := store.SearchMessages(ctx, w.workspace, ada.id, chat.SearchInput{Query: "rocket", AuthorID: &ada.id})
		if err != nil {
			t.Fatal(err)
		}
		ids := []string{}
		for _, hit := range page.Items {
			ids = append(ids, hit.Message.ID.String())
		}
		a2Equal(t, "from:", ids, []string{root})
	})
}
