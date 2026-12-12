package main

import (
	"context"
	"encoding/base64"
	"log"
	"strings"
	"time"
)

// Use the configured Live model and the same playback path as a spoken reply.
func (s *session) speakSpotifyAnnouncement(selection M) {
	text, _ := selection["announcement"].(string)
	if strings.TrimSpace(text) == "" {
		return
	}
	if err := s.send(M{"clientContent": M{
		"turns":        []M{{"role": "user", "parts": []M{{"text": "Подтверждение Spotify для озвучивания: " + text}}}},
		"turnComplete": true,
	}}); err != nil {
		log.Println("Spotify Live announcement request:", clean(err))
		return
	}
	// This runs inside the session's reader after the microphone is closed.
	_ = s.conn.SetReadDeadline(time.Now().Add(7 * time.Second))
	defer s.conn.SetReadDeadline(time.Time{})
	defer s.finishPlayer(false)
	var played int
	var transcript strings.Builder
	for {
		var event M
		if err := s.conn.ReadJSON(&event); err != nil {
			log.Println("Spotify Live announcement ended:", clean(err))
			return
		}
		// A quick play command can race a model tool call for the same
		// request. Resolve it without starting another playback operation.
		if responses := announcementToolResponses(event, text); len(responses) > 0 {
			if err := s.send(M{"toolResponse": M{"functionResponses": responses}}); err != nil {
				log.Println("Spotify announcement tool response:", clean(err))
				return
			}
		}
		content, _ := event["serverContent"].(map[string]any)
		output, _ := content["outputTranscription"].(map[string]any)
		if part, ok := output["text"].(string); ok {
			transcript.WriteString(part)
		}
		turn, _ := content["modelTurn"].(map[string]any)
		parts, _ := turn["parts"].([]any)
		for _, item := range parts {
			part, _ := item.(map[string]any)
			inline, _ := part["inlineData"].(map[string]any)
			encoded, _ := inline["data"].(string)
			audio, err := base64.StdEncoding.DecodeString(encoded)
			if err != nil || len(audio) == 0 {
				continue
			}
			if err := s.play(audio); err != nil {
				log.Println("Spotify Live announcement playback:", clean(err))
				return
			}
			played += len(audio)
		}
		if content["turnComplete"] == true && played > 0 {
			log.Printf("Spotify announcement in current Gemini session: %d audio bytes, output %q", played, transcript.String())
			return
		}
	}
}

// Leave the channel to session cleanup on cancellation so it can pause
// playback if the receiver acknowledges the launch after the user stops.
func waitMusicLaunch(ctx context.Context, launch *chan M) (M, bool) {
	select {
	case <-ctx.Done():
		return nil, false
	case result := <-*launch:
		*launch = nil
		if ctx.Err() != nil {
			if result["ok"] == true {
				_, _ = wampCall("com.harman.gva.pause")
			}
			return nil, false
		}
		return result, true
	}
}

func announcementToolResponses(event M, text string) []M {
	call, _ := event["toolCall"].(M)
	functions, _ := call["functionCalls"].([]any)
	var responses []M
	for _, item := range functions {
		f, _ := item.(M)
		name, _ := f["name"].(string)
		if name == "" {
			continue
		}
		response := M{"ok": false, "error": "Только озвучь подтверждение Spotify."}
		if name == "play_music" {
			response = M{"ok": true, "status": "ready_to_play", "announcement": text}
		}
		responses = append(responses, M{"id": f["id"], "name": name, "response": response})
	}
	return responses
}
