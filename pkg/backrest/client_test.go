package backrest

import (
	"context"
	"net/http/httptest"
	"testing"

	"connectrpc.com/connect"
	v1 "github.com/garethgeorge/backrest/gen/go/v1"
	"github.com/garethgeorge/backrest/gen/go/v1/v1connect"
)

type testBackrest struct {
	v1connect.UnimplementedBackrestHandler
	t        *testing.T
	wantAuth string
}

func (s *testBackrest) AddRepo(_ context.Context, req *connect.Request[v1.AddRepoRequest]) (*connect.Response[v1.Config], error) {
	if req.Header().Get("Authorization") != s.wantAuth || req.Msg.GetRepo().GetId() != "demo" {
		s.t.Error("unexpected AddRepo authorization or repository")
	}
	return connect.NewResponse(&v1.Config{Instance: "test"}), nil
}

func (s *testBackrest) DoRepoTask(_ context.Context, req *connect.Request[v1.DoRepoTaskRequest]) (*connect.Response[v1.ScheduleTaskResponse], error) {
	if req.Header().Get("Authorization") != s.wantAuth || req.Msg.GetRepoId() != "demo" || req.Msg.GetTask() != v1.DoRepoTaskRequest_TASK_STATS {
		s.t.Error("unexpected DoRepoTask authorization or task")
	}
	return connect.NewResponse(&v1.ScheduleTaskResponse{}), nil
}

func TestBackrestRequests(t *testing.T) {
	for _, tc := range []struct {
		name string
		auth Auth
		want string
	}{
		{"anonymous", Auth{}, ""},
		{"basic", Auth{BasicUsername: "user", BasicPassword: "pass"}, "Basic dXNlcjpwYXNz"},
		{"bearer takes priority", Auth{BearerToken: "token", BasicUsername: "user", BasicPassword: "pass"}, "Bearer token"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, handler := v1connect.NewBackrestHandler(&testBackrest{t: t, wantAuth: tc.want})
			server := httptest.NewServer(handler)
			defer server.Close()
			c := New(server.URL, tc.auth)
			cfg, err := c.AddRepo(t.Context(), &v1.Repo{Id: "demo"})
			if err != nil || cfg.GetInstance() != "test" {
				t.Fatalf("AddRepo returned %v, %v", cfg, err)
			}
			if err := c.DoRepoTask(t.Context(), "demo", v1.DoRepoTaskRequest_TASK_STATS); err != nil {
				t.Fatal(err)
			}
		})
	}
}
