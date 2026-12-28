package cmd

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/argon-lab/argon/v2/pkg/walcli"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
)

func TestCheckoutAgainSaysSoInsteadOfCountingNothing(t *testing.T) {
	uri := os.Getenv("ARGON_TEST_MONGODB_URI")
	if uri == "" {
		t.Skip("set ARGON_TEST_MONGODB_URI to run deployment checks")
	}
	t.Setenv("ARGON_METADATA_DB", "argon_cli_checkout_"+primitive.NewObjectID().Hex())
	ctx := context.Background()
	services, err := walcli.NewServicesAt(uri, metadataDatabase())
	if err != nil {
		t.Fatal(err)
	}
	var physical string
	t.Cleanup(func() {
		if physical != "" {
			_ = services.Client.Database(physical).Drop(ctx)
		}
		_ = services.Client.Database(metadataDatabase()).Drop(ctx)
		_ = services.Client.Disconnect(ctx)
	})
	project, err := services.Projects.CreateProject("shop")
	if err != nil {
		t.Fatal(err)
	}
	writer, err := services.WriterFor(project.Name, "main")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Put(ctx, "orders", bson.M{"_id": "o1"}); err != nil {
		t.Fatal(err)
	}

	checkout := func(args ...string) string {
		t.Helper()
		stdout, stderr, err := invokeCLI(t, uri, append([]string{"checkout", "-p", "shop"}, args...)...)
		if err != nil {
			t.Fatalf("checkout: %v %s", err, stderr)
		}
		return stdout
	}
	first := checkout()
	var again map[string]any
	if err := json.Unmarshal([]byte(checkout("-o", "json")), &again); err != nil {
		t.Fatal(err)
	}
	physical, _ = again["physical_db"].(string)
	if !strings.Contains(first, "1 collection(s), 1 document(s)") {
		t.Errorf("the first checkout must count what it built:\n%s", first)
	}
	if again["already_checked_out"] != true || again["indexes"] != nil {
		t.Errorf("the second checkout must say so and leave the counts out: %v", again)
	}
	text := checkout()
	if !strings.HasPrefix(text, "Already checked out (head LSN ") || strings.Contains(text, "document(s)") || !strings.Contains(text, physical) {
		t.Errorf("want the new wording with the connection string:\n%s", text)
	}
}
