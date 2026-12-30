package commandlist_test

import (
	"encoding/json/v2"
	"reflect"
	"testing"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/ext/commandlist"
)

// The spec's results decode into a Result, which encodes as the same
// JSON, its keys in the order apron.Marshal writes them.
func TestSpecExamples(t *testing.T) {
	for _, example := range []string{
		`{"commands": [
			{"name": "approve", "group": "member", "description": "Approve the agent's request that you reply to", "uses": ["room_id", "reply_to"], "requires": ["reply_to"]},
			{"name": "avatar", "group": "member", "description": "Set your avatar from one attached image", "uses": ["body.embeds"], "requires": ["body.embeds"]},
			{"name": "embed-terminal", "group": "all", "description": "Get a link to stream a terminal into this room, such as a build", "hint": "[<title>]", "uses": ["room_id", "reply_to"], "requires": ["room_id"]},
			{"name": "emoji add", "group": "role", "description": "Add a custom emoji, or replace its image, from one attached image", "hint": ":<name>:", "uses": ["body.embeds"], "requires": ["body.embeds"]},
			{"name": "emoji remove", "group": "role", "description": "Remove a custom emoji", "hint": ":<name>:"},
			{"name": "help", "group": "all", "description": "List the commands that you can use"},
			{"name": "kick", "group": "admin", "description": "Remove a user from this room", "hint": "@user [<reason>]", "uses": ["room_id", "body.mentions"], "requires": ["room_id", "body.mentions"]},
			{"name": "server", "group": "admin", "description": "Show this server's title, description, and avatar"},
			{"name": "server avatar", "group": "admin", "description": "Set this server's avatar from one attached image, or clear it without one", "uses": ["body.embeds"]},
			{"name": "server title", "group": "admin", "description": "Set this server's title, or clear it", "hint": "[<text>]"}
		]}`,
		`{"commands": [{"name": "help"}, {"name": "kick"}, {"name": "server"}]}`,
		`{"commands": []}`,
	} {
		var result commandlist.Result
		if err := json.Unmarshal([]byte(example), &result); err != nil {
			t.Fatal(err)
		}
		encoded, err := apron.Marshal(result)
		if err != nil {
			t.Fatal(err)
		}
		var want, got any
		_ = json.Unmarshal([]byte(example), &want)
		_ = json.Unmarshal(encoded, &got)
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s encoded as %s", example, encoded)
		}
	}
	kick := commandlist.Command{
		Name: "kick", Group: commandlist.GroupAdmin, Description: "Remove a user from this room", Hint: "@user [<reason>]",
		Uses: []string{commandlist.FieldRoom, commandlist.FieldMentions}, Requires: []string{commandlist.FieldRoom, commandlist.FieldMentions},
	}
	if got, _ := apron.Marshal(kick); string(got) != `{"description":"Remove a user from this room","group":"admin","hint":"@user [<reason>]","name":"kick","requires":["room_id","body.mentions"],"uses":["room_id","body.mentions"]}` {
		t.Errorf("kick encoded as %s", got)
	}
	if commandlist.Method != "ext:"+commandlist.Key {
		t.Errorf("Method %q", commandlist.Method)
	}
}
