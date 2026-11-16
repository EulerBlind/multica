package infoflow

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"icode.baidu.com/baidu/baidu-hi/infoflow-go-sdk/bot/im"
)

func TestClientSDKTokenAndBusinessErrors(t *testing.T) {
	tokenOK := func(w http.ResponseWriter) {
		_, _ = w.Write([]byte(`{"code":"ok","data":{"errcode":0,"errmsg":"ok","app_access_token":"tok","expire":7200}}`))
	}
	cases := []struct {
		name     string
		business string
		check    func(*testing.T, error)
	}{
		{
			name:     "api not allowed is permission",
			business: `{"code":"ok","data":{"errcode":40000,"errmsg":"Api not allowed"}}`,
			check: func(t *testing.T, err error) {
				if !IsPermissionNotGranted(err) {
					t.Fatalf("expected permission error, got %v", err)
				}
			},
		},
		{
			name:     "lack param is not permission",
			business: `{"code":"ok","data":{"errcode":40000,"errmsg":"lack param"}}`,
			check: func(t *testing.T, err error) {
				if err == nil {
					t.Fatal("expected error")
				}
				if IsPermissionNotGranted(err) {
					t.Fatalf("40000/lack param must NOT be classified as permission, got %v", err)
				}
			},
		},
		{
			name:     "text too long",
			business: `{"code":"ok","data":{"errcode":40061,"errmsg":"message text length exceed limit"}}`,
			check: func(t *testing.T, err error) {
				if !IsMessageTooLong(err) {
					t.Fatalf("expected message-too-long, got %v", err)
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path == "/auth/app_access_token" {
					tokenOK(w)
					return
				}
				_, _ = w.Write([]byte(tc.business))
			}))
			defer srv.Close()
			c := NewClient(srv.Client(), srv.URL)
			_, err := c.SendUserMessage(context.Background(), "k", "s", infosdkUserSend{ToUser: "u1", Text: "hi"})
			tc.check(t, err)
		})
	}

	t.Run("group too long", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/auth/app_access_token" {
				tokenOK(w)
				return
			}
			_, _ = w.Write([]byte(`{"code":"ok","data":{"errcode":40060,"errmsg":"message body length exceed limit"}}`))
		}))
		defer srv.Close()
		c := NewClient(srv.Client(), srv.URL)
		_, err := c.SendGroupMessage(context.Background(), "k", "s", infosdkGroupSend{
			AgentID: "14534", ToID: 123, MsgType: msgTypeText, Body: []im.GroupBody{{Type: "TEXT", Content: "hi"}},
		})
		if !IsMessageTooLong(err) {
			t.Fatalf("40060 must classify as ErrMessageTooLong, got %v", err)
		}
	})
}
