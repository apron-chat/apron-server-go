package main

import (
	"testing"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/aprond"
	"github.com/apron-chat/apron-server-go/aprond/aprondtest"
)

func TestAssistantAnswersMentions(t *testing.T) {
	// Its settings take their defaults: the bot is @assistant.
	server := aprondtest.Serve(t, aprond.DefaultConfig(), &Assistant{})
	ada := server.Guest("Ada")
	question, err := ada.Post("general", "@assistant what is up?", aprond.Mention("assistant"))
	if err != nil {
		t.Fatal(err)
	}
	// The reply grows as an append embed, then its final snapshot has the
	// whole text.
	reply := ada.Message(func(m apron.Message) bool {
		return m.From.UserID == "assistant" && m.ReplyTo.MessageID.String() == question && len(m.Body.Embeds) == 0
	})
	if reply.Body.Text != "You asked: @assistant what is up?" {
		t.Fatalf("reply = %q", reply.Body.Text)
	}
}
