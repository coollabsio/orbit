package app

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"slices"
	"strings"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/markdown"
	"github.com/egoist/mygo/ui/mobile"

	"github.com/coollabsio/orbit/apps/mygo/internal/api"
	"github.com/coollabsio/orbit/apps/mygo/internal/model"
)

// chatPoll is how often an open conversation asks for new messages. The web hears them on its websocket; this
// app polls until it speaks the realtime protocol.
const chatPoll = 5 * time.Second

type chatData struct {
	Conversations []api.Conversation
	Categories    []api.ChatCategory
	States        map[string]api.ConversationState
}

func (w *ws) loadChat(ctx context.Context, _ int) (chatData, error) {
	c := w.client()
	convs, err := c.Conversations(ctx, w.id)
	if err != nil {
		return chatData{}, err
	}
	cats, err := c.ChatCategories(ctx, w.id)
	if err != nil {
		return chatData{}, err
	}
	states, err := c.ChatStates(ctx, w.id)
	if err != nil {
		return chatData{}, err
	}
	return chatData{convs, cats, model.ByID(states, func(s api.ConversationState) string { return s.ConversationID })}, nil
}

// chats is the chat sidebar: favorites, channels, categories and direct messages, with unread counts.
func (w *ws) chats() {
	data := ui.NewAsync(w.version.Get, w.loadChat)
	refreshing := ui.NewSignal(false)
	w.screen("Chat", nil, func() {
		boundary(func() { ui.Refresh(data) }, func() {
			ui.ScrollView().PullToRefresh(refreshing, func() { ui.Refresh(data); refreshing.Set(false) }).Style(fill).Children(func() {
				ui.Dynamic(func() {
					d, meta := data.Get(), w.data.Get()
					sections := model.ChatSections(d.Conversations, d.Categories, d.States)
					if len(sections) == 0 {
						empty("No conversations yet.")
					}
					for _, sec := range sections {
						mobile.Section(sec.Name, func() {
							for _, cv := range sec.Conversations {
								st := d.States[cv.ID]
								name := model.ConversationName(cv, meta.People, w.me().ID)
								if cv.Kind == "channel" || cv.Kind == "" {
									name = "# " + name
								}
								mobile.ListRow(mobile.RowOptions{
									Title:    name,
									Subtitle: cv.Topic,
									Trailing: func() {
										if st.UnreadCount > 0 {
											label := itoa(st.UnreadCount)
											if st.MentionCount > 0 {
												label = "@ " + label
											}
											ui.Badge(label)
										}
									},
									Disclosure: true,
								}).OnClick(func() { w.router.Push("/chat/" + cv.ID) })
							}
						})
					}
				})
			})
		})
	})
}

// conversation shows a conversation's latest messages, oldest first, and sends new ones. Threads, reactions,
// files and edits are on the web for now.
func (w *ws) conversation(id string) {
	chat := ui.NewAsync(w.version.Get, w.loadChat)
	messages := ui.NewSignalFunc[[]api.Message](nil, nil)
	before := ui.NewSignal("")
	loaded := ui.NewSignal(false)
	loadErr := ui.NewSignal("")
	body := ui.NewSignal("")
	sending := ui.NewSignal(false)
	var list *ui.ListElement[api.Message, string]

	merge := func(page []api.Message) {
		messages.Update(func(cur []api.Message) []api.Message {
			byID := model.ByID(cur, func(m api.Message) string { return m.ID })
			for _, m := range page {
				byID[m.ID] = m
			}
			out := make([]api.Message, 0, len(byID))
			for _, m := range byID {
				if m.ThreadRootID == nil {
					out = append(out, m)
				}
			}
			slices.SortFunc(out, func(a, b api.Message) int {
				return cmp.Or(cmp.Compare(a.CreatedAt, b.CreatedAt), cmp.Compare(a.ID, b.ID))
			})
			return out
		})
	}
	scrollEnd := func() {
		if list != nil && list.Valid() {
			if n := len(messages.Peek()); n > 0 {
				list.ScrollTo(n-1, s.End)
			}
		}
	}
	fetch := func(older bool) {
		cursor := ""
		if older {
			cursor = before.Peek()
		}
		w.run(func(ctx context.Context) func() {
			page, err := w.client().Messages(ctx, w.id, id, cursor)
			if err == nil && !older {
				_ = w.client().MarkConversationRead(ctx, w.id, id)
			}
			return func() {
				if err != nil {
					if !loaded.Peek() {
						loadErr.Set(message(err))
					}
					return
				}
				first := !loaded.Peek()
				loaded.Set(true)
				loadErr.Set("")
				n := len(messages.Peek())
				merge(page.Items)
				if older || first {
					before.Set(deref(page.Before))
				}
				if first || (!older && len(messages.Peek()) > n) {
					scrollEnd()
				}
			}
		})
	}
	fetch(false)
	var tick func()
	var cancel func()
	tick = func() {
		fetch(false)
		cancel = w.c.After(chatPoll, tick)
	}
	cancel = w.c.After(chatPoll, tick)
	ui.OnCleanup(func() {
		if cancel != nil {
			cancel()
		}
	})

	send := func() {
		text := strings.TrimSpace(body.Peek())
		if text == "" || sending.Peek() {
			return
		}
		sending.Set(true)
		nonce := newNonce()
		w.run(func(ctx context.Context) func() {
			m, err := w.client().SendMessage(ctx, w.id, id, text, nonce)
			return func() {
				sending.Set(false)
				if err != nil {
					w.c.Toast(message(err))
					return
				}
				body.Set("")
				merge([]api.Message{m})
				scrollEnd()
			}
		})
	}

	w.screen("Conversation", nil, func() {
		ui.Column().Style(fill).Children(func() {
			ui.Errored(func(error, func()) {}, func() {
				ui.Loading(func() {}, func() {
					ui.Dynamic(func() {
						d, meta := chat.Get(), w.data.Get()
						for _, cv := range d.Conversations {
							if cv.ID == id {
								ui.Text(model.ConversationName(cv, meta.People, w.me().ID)).Style(s.FontWeight(600), s.Padding(4, 16))
								if cv.Topic != "" {
									ui.Text(cv.Topic).Style(muted, s.FontSize(13), s.Padding(0, 16, 4, 16))
								}
							}
						}
					})
				})
			})
			ui.Divider()
			ui.Box().Style(s.Grow(1), s.MinHeight(0), s.Width(s.Fill)).Children(func() {
				ui.Show(loaded, func() {
					ui.Show(func() bool { return len(messages.Get()) == 0 }, func() {
						empty("No messages yet. Say hello.")
					}, func() {
						ui.Column().Style(fill).Children(func() {
							ui.Show(func() bool { return before.Get() != "" }, func() {
								ui.Button("Load earlier messages").OnClick(func() { fetch(true) }).Style(s.Margin(8, 16))
							})
							list = ui.List(messages, func(m api.Message) string { return m.ID }, func(m api.Message, _ ui.ListRow) {
								w.messageRow(m)
							}).RowStyle(s.Padding(6, 16)).Style(s.Grow(1), s.Width(s.Fill))
						})
					})
				}, func() {
					ui.Show(func() bool { return loadErr.Get() != "" }, func() {
						centered(func() {
							ui.Text(loadErr).Style(muted, s.TextAlign(s.Center))
							ui.Button("Try again").OnClick(func() { fetch(false) })
						})
					}, func() { centered(func() { ui.Spinner() }) })
				})
			})
			ui.Divider()
			ui.Row().Style(s.Width(s.Fill), s.Gap(8), s.Padding(8, 12), s.Align(s.End)).Children(func() {
				ui.TextArea(body).Lines(1, 6).Placeholder("Message").OnSubmit(send).Label("Message").Style(s.Grow(1))
				ui.PrimaryButton("Send").Disabled(func() bool { return sending.Get() || strings.TrimSpace(body.Get()) == "" }).OnClick(send)
			})
		})
	})
}

func (w *ws) messageRow(m api.Message) {
	ui.Column().Style(s.Width(s.Fill), s.Gap(2)).Children(func() {
		ui.Dynamic(func() {
			meta := w.data.Get()
			head := cmpOr(meta.name(m.AuthorID), "Someone") + " · " + model.Ago(m.CreatedAt, w.o.Now())
			if m.EditedAt != nil {
				head += " · edited"
			}
			ui.Text(head).Style(muted, s.FontSize(12))
		})
		switch {
		case m.Deleted:
			ui.Text("This message was deleted.").Style(muted)
		case m.Kind != "" && m.Kind != "message" && m.Kind != "user":
			ui.Text(cmpOr(m.Body, m.Kind)).Style(muted)
		default:
			ui.Dynamic(func() {
				markdown.View(model.MentionText(m.Body, w.data.Get().People), &markdown.Options{PreserveLineBreaks: true})
			})
		}
		if m.ReplyCount > 0 {
			ui.Text(itoa(m.ReplyCount)+" replies in the thread, on the web").Style(muted, s.FontSize(12))
		}
	})
}

func newNonce() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}
