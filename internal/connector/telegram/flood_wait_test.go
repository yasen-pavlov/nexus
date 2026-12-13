package telegram

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/muty/nexus/internal/model"
)

func TestRetryFloodWait_ServerDelay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		calls := 0
		got, err := retryFloodWait(context.Background(), func() (int, error) {
			calls++
			switch calls {
			case 1:
				return 0, fmt.Errorf("history: %w", tgerr.New(420, "FLOOD_WAIT_23"))
			case 2:
				if elapsed := time.Since(start); elapsed != 24*time.Second {
					t.Fatalf("first retry after %s, want 24s", elapsed)
				}
				return 0, tgerr.New(420, "FLOOD_WAIT_30")
			default:
				if elapsed := time.Since(start); elapsed != 55*time.Second {
					t.Fatalf("second retry after %s, want 55s", elapsed)
				}
				return 42, nil
			}
		})
		if err != nil || got != 42 || calls != 3 {
			t.Fatalf("result=%d err=%v calls=%d", got, err, calls)
		}
	})
}

func TestRetryFloodWait_Exhausted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		flood := tgerr.New(420, "FLOOD_WAIT_30")
		start := time.Now()
		calls := 0
		_, err := retryFloodWait(context.Background(), func() (int, error) {
			calls++
			return 0, flood
		})
		if !errors.Is(err, flood) || calls != 4 {
			t.Fatalf("err=%v calls=%d, want original error after four attempts", err, calls)
		}
		if elapsed := time.Since(start); elapsed != 93*time.Second {
			t.Fatalf("elapsed=%s, want three complete 31s waits", elapsed)
		}
	})
}

func TestRetryFloodWait_NonFloodError(t *testing.T) {
	want := tgerr.New(400, "CHANNEL_PRIVATE")
	calls := 0
	_, err := retryFloodWait(context.Background(), func() (int, error) {
		calls++
		return 0, want
	})
	if !errors.Is(err, want) || calls != 1 {
		t.Fatalf("err=%v calls=%d, want original error without retry", err, calls)
	}
}

func TestRetryFloodWait_CanceledBeforeRequest(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := retryFloodWait(ctx, func() (int, error) {
		t.Fatal("request issued after cancellation")
		return 0, nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err=%v, want context.Canceled", err)
	}
}

func TestRetryFloodWait_CanceledDuringWait(t *testing.T) {
	for _, deadline := range []bool{false, true} {
		t.Run(fmt.Sprintf("deadline=%t", deadline), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				want := context.Canceled
				if deadline {
					cancel()
					ctx, cancel = context.WithTimeout(context.Background(), 10*time.Second)
					want = context.DeadlineExceeded
				} else {
					go func() {
						time.Sleep(10 * time.Second)
						cancel()
					}()
				}
				defer cancel()
				start := time.Now()
				calls := 0
				_, err := retryFloodWait(ctx, func() (int, error) {
					calls++
					return 0, tgerr.New(420, "FLOOD_WAIT_7200")
				})
				if !errors.Is(err, want) || calls != 1 || time.Since(start) != 10*time.Second {
					t.Fatalf("err=%v calls=%d elapsed=%s, want prompt cancellation without retry", err, calls, time.Since(start))
				}
			})
		})
	}
}

type floodWaitAPI struct {
	mockTelegramAPI
	history func(context.Context, *tg.MessagesGetHistoryRequest) (tg.MessagesMessagesClass, error)
	dialogs func(context.Context, *tg.MessagesGetDialogsRequest) (tg.MessagesDialogsClass, error)
}

func (a *floodWaitAPI) MessagesGetHistory(ctx context.Context, req *tg.MessagesGetHistoryRequest) (tg.MessagesMessagesClass, error) {
	return a.history(ctx, req)
}

func (a *floodWaitAPI) MessagesGetDialogs(ctx context.Context, req *tg.MessagesGetDialogsRequest) (tg.MessagesDialogsClass, error) {
	if a.dialogs != nil {
		return a.dialogs(ctx, req)
	}
	return a.mockTelegramAPI.MessagesGetDialogs(ctx, req)
}

func TestCollectChatHistory_FloodWaitPreservesPage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var offsets []int
		api := &floodWaitAPI{history: func(_ context.Context, req *tg.MessagesGetHistoryRequest) (tg.MessagesMessagesClass, error) {
			offsets = append(offsets, req.OffsetID)
			switch len(offsets) {
			case 1:
				messages := make([]tg.MessageClass, 100)
				for i := range messages {
					messages[i] = &tg.Message{ID: 200 - i, Date: 1000, Message: "fixture"}
				}
				return &tg.MessagesMessages{Messages: messages}, nil
			case 2:
				return nil, tgerr.New(420, "FLOOD_WAIT_23")
			case 3:
				return &tg.MessagesMessages{Messages: []tg.MessageClass{&tg.Message{ID: 100, Date: 1000, Message: "tail"}}}, nil
			default:
				t.Fatal("unexpected extra history request")
				return nil, nil
			}
		}}
		c := &Connector{}
		records, messages, err := c.collectChatHistory(context.Background(), api, &tg.InputPeerChat{ChatID: 1}, map[int64]*tg.User{}, 900)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(offsets, []int{0, 101, 101}) {
			t.Fatalf("offsets=%v, failed page must be retried unchanged", offsets)
		}
		if len(records) != 101 || len(messages) != 101 {
			t.Fatalf("records=%d messages=%d, want all 101 messages exactly once", len(records), len(messages))
		}
		for i, m := range messages {
			if want := 200 - i; m.ID != want || records[i].ID != want {
				t.Fatalf("message %d: id=%d record=%d want=%d", i, m.ID, records[i].ID, want)
			}
		}
	})
}

func TestFetchAllDialogs_FloodWaitPreservesPage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		api := &floodWaitAPI{dialogs: func(_ context.Context, req *tg.MessagesGetDialogsRequest) (tg.MessagesDialogsClass, error) {
			calls++
			if req.OffsetID != 0 || req.OffsetDate != 0 {
				t.Fatalf("unexpected page advance: offset=%d date=%d", req.OffsetID, req.OffsetDate)
			}
			if calls == 1 {
				return nil, tgerr.New(420, "FLOOD_WAIT_30")
			}
			return &tg.MessagesDialogs{Chats: []tg.ChatClass{&tg.Chat{ID: 1}}}, nil
		}}
		chats, _, err := fetchAllDialogs(context.Background(), api)
		if err != nil || calls != 2 || len(chats) != 1 || chatIdentifier(chats[0]) != "1" {
			t.Fatalf("chats=%d err=%v calls=%d", len(chats), err, calls)
		}
	})
}

func TestStreamWithAPI_FloodRecoveryAdvancesCheckpoint(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		api := &floodWaitAPI{
			mockTelegramAPI: mockTelegramAPI{dialogs: &tg.MessagesDialogs{Chats: []tg.ChatClass{&tg.Chat{ID: 1}}}},
			history: func(_ context.Context, req *tg.MessagesGetHistoryRequest) (tg.MessagesMessagesClass, error) {
				calls++
				if req.OffsetID != 0 {
					t.Fatalf("retry advanced offset to %d", req.OffsetID)
				}
				if calls == 1 {
					return nil, tgerr.New(420, "FLOOD_WAIT_23")
				}
				return &tg.MessagesMessages{Messages: []tg.MessageClass{&tg.Message{ID: 55, Date: 1000, Message: "fixture"}}}, nil
			},
		}
		c := &Connector{}
		cursor := &model.SyncCursor{CursorData: map[string]any{"last_message_date": float64(900)}}
		items := make(chan model.FetchItem, 16)
		err := c.streamWithAPI(context.Background(), api, &stubDownloader{}, cursor, 0, items)
		close(items)
		if err != nil {
			t.Fatal(err)
		}
		var canonical, checkpoints int
		for item := range items {
			if item.Err != nil {
				t.Fatal(item.Err)
			}
			if item.Doc != nil && item.Doc.SourceID == "1:55:msg" {
				canonical++
			}
			if item.Checkpoint != nil {
				checkpoints++
				if ts := item.Checkpoint.CursorData["last_message_date"].(float64); ts <= 900 {
					t.Fatalf("successful retry did not advance checkpoint: %v", ts)
				}
			}
		}
		if canonical != 1 || checkpoints != 1 || calls != 2 {
			t.Fatalf("canonical=%d checkpoints=%d calls=%d, want one indexed message and a successful checkpoint", canonical, checkpoints, calls)
		}
	})
}

func TestStreamWithAPI_CanceledFloodWaitDoesNotAdvanceCheckpoint(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		calls := 0
		api := &floodWaitAPI{
			mockTelegramAPI: mockTelegramAPI{dialogs: &tg.MessagesDialogs{Chats: []tg.ChatClass{&tg.Chat{ID: 1}, &tg.Chat{ID: 2}}}},
			history: func(_ context.Context, _ *tg.MessagesGetHistoryRequest) (tg.MessagesMessagesClass, error) {
				calls++
				return nil, tgerr.New(420, "FLOOD_WAIT_30")
			},
		}
		c := &Connector{}
		items := make(chan model.FetchItem, 16)
		err := c.streamWithAPI(ctx, api, &stubDownloader{}, nil, 0, items)
		close(items)
		if !errors.Is(err, context.DeadlineExceeded) || calls != 1 {
			t.Fatalf("err=%v calls=%d, want cancellation without retrying another chat", err, calls)
		}
		for item := range items {
			if item.Checkpoint != nil {
				t.Fatal("canceled sync advanced its cursor")
			}
		}
	})
}

func TestStreamWithAPI_FloodExhaustionStopsWithoutCheckpoint(t *testing.T) {
	for _, private := range []bool{false, true} {
		t.Run(fmt.Sprintf("private=%t", private), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				roster := &tg.MessagesDialogs{Users: []tg.UserClass{&tg.User{ID: 3}, &tg.User{ID: 4}}}
				if !private {
					roster.Chats = []tg.ChatClass{&tg.Chat{ID: 1}, &tg.Chat{ID: 2}}
				}
				calls := 0
				flood := tgerr.New(420, "FLOOD_WAIT_30")
				api := &floodWaitAPI{
					mockTelegramAPI: mockTelegramAPI{dialogs: roster},
					history: func(_ context.Context, _ *tg.MessagesGetHistoryRequest) (tg.MessagesMessagesClass, error) {
						calls++
						return nil, flood
					},
				}
				c := &Connector{}
				items := make(chan model.FetchItem, 16)
				err := c.streamWithAPI(context.Background(), api, &stubDownloader{}, nil, 0, items)
				close(items)
				if !errors.Is(err, flood) || calls != 4 {
					t.Fatalf("err=%v calls=%d, must stop before requesting another chat", err, calls)
				}
				for item := range items {
					if item.Checkpoint != nil || item.Doc != nil {
						t.Fatal("incomplete history emitted a document or advanced the cursor")
					}
				}
			})
		})
	}
}
