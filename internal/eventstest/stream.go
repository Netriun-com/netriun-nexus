// SPDX-License-Identifier: AGPL-3.0-only

// Package eventstest reads real SSE responses for API and process integration tests.
package eventstest

import (
	"bufio"
	"context"
	"net/http"
	"strings"
	"testing"
	"time"
)

type Frame struct{ ID, Type, Data, Comment string }
type Stream struct {
	Response *http.Response
	Frames   chan Frame
	Done     chan struct{}
	cancel   context.CancelFunc
}

func Open(t *testing.T, client *http.Client, url, token, last string) *Stream {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	request, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	request.AddCookie(&http.Cookie{Name: "nexus_session", Value: token})
	if last != "" {
		request.Header.Set("Last-Event-ID", last)
	}
	response, err := client.Do(request)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	s := &Stream{Response: response, Frames: make(chan Frame, 2048), Done: make(chan struct{}), cancel: cancel}
	t.Cleanup(s.Close)
	if response.StatusCode != 200 {
		return s
	}
	go func() {
		defer close(s.Done)
		defer close(s.Frames)
		scanner := bufio.NewScanner(response.Body)
		scanner.Buffer(make([]byte, 4096), 1024*1024)
		frame := Frame{}
		for scanner.Scan() {
			line := scanner.Text()
			if line == "" {
				select {
				case s.Frames <- frame:
				case <-ctx.Done():
					return
				}
				frame = Frame{}
				continue
			}
			key, value, ok := strings.Cut(line, ":")
			if !ok {
				continue
			}
			value = strings.TrimPrefix(value, " ")
			switch key {
			case "id":
				frame.ID = value
			case "event":
				frame.Type = value
			case "data":
				frame.Data += value
			case "":
				frame.Comment = value
			}
		}
	}()
	return s
}
func (s *Stream) Close() { s.cancel(); s.Response.Body.Close() }
func (s *Stream) Next(t *testing.T, timeout time.Duration) Frame {
	t.Helper()
	select {
	case frame, ok := <-s.Frames:
		if !ok {
			t.Fatal("stream ended before expected frame")
		}
		return frame
	case <-time.After(timeout):
		t.Fatal("timed out waiting for SSE frame")
	}
	return Frame{}
}
