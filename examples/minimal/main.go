// Command minimal is a whole Apron server in under two hundred lines, built
// on package apron/server rather than the reference server, package aprond:
// one room, guests, profiles, commands (package apron/server/commands),
// and a bot that answers its mentions (package apron/bot), with its state
// in a map. It is the starting point
// for a server that keeps its own state, such as a bridge or a gateway in
// front of another chat system.
//
//	go run ./examples/minimal --addr 127.0.0.1:8080
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net/http"
	"strings"
	"sync"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/bot"
	"github.com/apron-chat/apron-server-go/apron/server"
	"github.com/apron-chat/apron-server-go/apron/server/commands"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:8080", "address to listen on")
	flag.Parse()
	chat := NewChat()
	mux := http.NewServeMux()
	mux.Handle("/ws", chat.Server)
	log.Printf("listening on ws://%s/ws", *addr)
	log.Fatal(http.ListenAndServe(*addr, mux))
}

// Chat is a one-room chat: the backend of its server.Server.
type Chat struct {
	Server   *server.Server
	clock    server.Clock
	commands commands.Router

	mu       sync.Mutex
	guests   int
	messages map[apron.LogID]bool
}

const room = "general"

func NewChat() *Chat {
	c := &Chat{messages: make(map[apron.LogID]bool)}
	// The Router answers /help, and lists the commands for clients that
	// complete them (ext:command_list).
	c.commands.MustAdd(commands.Command{
		Name:  "nick",
		Forms: []commands.Form{{Usage: "/nick <name>", Help: "change your name"}},
		Run:   c.nick,
	})
	c.Server = server.New(c, server.Config{
		Messages: c,
		Profiles: c,
		Commands: &c.commands,
		// The one room: a request that names another is refused before
		// a handler sees it, as one for a room that does not exist.
		OnlyRoom: room,
		// Browsers open a WebSocket from the page's origin, and by
		// default only the server's own may: a web client served from
		// elsewhere, such as a dev server on another port, needs its
		// origin let in, as server.OriginPatterns("localhost:*") does. This
		// server signs in guests, with no cookies for another site's page
		// to use, so it lets in any.
		CheckOrigin: server.AnyOrigin,
	})
	c.Server.Handle(commands.ListMethod, c.commands.ListHandler())
	// The bot is a user on a connection of its own, in process: what it
	// posts goes through Message, as anyone's does. Its connection opens
	// at once, so it starts once c.Server is set, for the handlers its
	// connection calls.
	local := func(_ context.Context, onFrame func(apron.Frame)) (apron.Conn, error) {
		return c.Server.Local(server.LocalOptions{User: apron.User{UserID: "echo", Name: "Echo"}, OnFrame: onFrame})
	}
	if _, err := bot.Start(local, bot.Options{OnMessage: echo}); err != nil {
		panic(err) // A Server that is not shut down opens it.
	}
	return c
}

// echo is the bot's: it answers a message that mentions it, or names it
// in its text, as in "echo: hi" from a client that sends no mentions, with
// what it said, as a reply.
func echo(ctx context.Context, b *bot.Bot, m apron.Message) {
	if b.Addressed(m) {
		_, _ = b.Reply(ctx, m, m.From.Name+" said: "+m.Body.Text)
	}
}

func (*Chat) ServerInfo(context.Context, *server.Conn) apron.ServerInfo {
	return apron.ServerInfo{Auth: []string{"guest"}, Agent: "apron-minimal/1", Title: "Minimal"}
}

// Each handler replies with reply.Send under c.mu, as it changes what the
// lock guards: sending never blocks, so every connection gets the frames in
// the order of the changes (§1), and a connection is signed in as Send
// queues its auth result, before anything broadcast after it.

func (c *Chat) Auth(_ context.Context, _ *server.Conn, p apron.AuthParams, reply server.Reply[apron.AuthResult]) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.guests++
	id := fmt.Sprintf("guest_%d", c.guests)
	name := strings.TrimSpace(p.Name)
	if name == "" {
		name = id
	}
	welcome, err := apron.Encode(apron.Notice(room, "Welcome, "+name+"! Try /help."))
	if err != nil {
		return err
	}
	// The welcome goes right after the result (§3.2.2). you is complete
	// (§3.3.1): this server publishes user_id and name, and both are set.
	return reply.Send(apron.AuthResult{You: apron.CurrentUser{UserID: id, Name: name}}, welcome)
}

func (c *Chat) Message(_ context.Context, conn *server.Conn, p apron.MessageParams, reply server.Reply[apron.MessageResult]) error {
	if !p.Body.HasContent() {
		return apron.InvalidParams("A new message needs text or embeds") // §3.5.1
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !p.ReplyTo.IsZero() && !c.messages[p.ReplyTo.MessageID] {
		return apron.InvalidParams("reply_to names no message")
	}
	id := c.clock.Next()
	// The sender as its connection keeps it, which is only read.
	from := conn.Identity()
	frame, err := apron.Encode(apron.Message{
		MessageID: id, LogID: id, RoomID: room, From: from, Body: p.Body, ReplyTo: p.ReplyTo,
	})
	if err != nil {
		return err
	}
	c.messages[id] = true
	// Every connection is in the one room; the sender's copy goes before
	// the result.
	c.Server.Broadcast(frame, nil)
	return reply.Send(apron.MessageResult{MessageID: id})
}

// Me changes the user's profile (§3.3.2): it tells what changed to the
// user's other connections as you, and to everyone else as new (§3.3.3),
// as everyone shares the one room, and answers with the complete object,
// the fields the change cleared as their empty values.
func (c *Chat) Me(_ context.Context, conn *server.Conn, p apron.MeParams, reply server.Reply[apron.CurrentUser]) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	// ApplyMe changes a copy of the identity.
	old := conn.Identity()
	you := server.ApplyMe(old, p)
	you.Name = strings.TrimSpace(you.Name)
	c.Server.PublishUser(server.UserChange{Before: old, After: you, Except: conn}, nil)
	return reply.Send(you.Complete(old))
}

// nick is /nick <name>: a rename, as me does it. Its effect, the user
// update, goes out before the result (§4.1).
func (c *Chat) nick(_ context.Context, call *commands.Call) error {
	if call.Args == "" {
		return call.UsageError("")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	// The new identity shares the old's roles and ext, which neither
	// changes.
	old := call.Conn.Identity()
	you := old
	you.Name = call.Args
	c.Server.PublishUser(server.UserChange{Before: old, After: you}, nil)
	return call.Done()
}
