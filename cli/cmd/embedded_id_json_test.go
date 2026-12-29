package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/argon-lab/argon/v2/pkg/walcli"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
)

func TestPlainJSONShowsAnEmbeddedIDAsAnObject(t *testing.T) {
	uri := os.Getenv("ARGON_TEST_MONGODB_URI")
	if uri == "" {
		t.Skip("set ARGON_TEST_MONGODB_URI to run deployment checks")
	}
	t.Setenv("ARGON_METADATA_DB", "argon_cli_embedded_id_"+primitive.NewObjectID().Hex())
	ctx := context.Background()
	services, err := walcli.NewServicesAt(uri, metadataDatabase())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = services.Client.Database(metadataDatabase()).Drop(ctx)
		_ = services.Client.Disconnect(ctx)
	})
	project, err := services.Projects.CreateProject("shop")
	if err != nil {
		t.Fatal(err)
	}
	id := bson.D{{Key: "z", Value: 1}, {Key: "b", Value: bson.D{{Key: "c", Value: 2}}}}
	put := func(branch string, n int) {
		t.Helper()
		writer, err := services.WriterFor("shop", branch)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := writer.Put(ctx, "items", bson.M{"_id": id, "n": n}); err != nil {
			t.Fatal(err)
		}
	}
	put("main", 1)
	main, err := services.Branches.GetBranch(project.ID, "main")
	if err != nil {
		t.Fatal(err)
	}
	edits, err := services.Branches.CreateBranch(project.ID, "edits", main.ID)
	if err != nil {
		t.Fatal(err)
	}
	put("edits", 2)
	edits, err = services.Branches.GetBranchByID(edits.ID)
	if err != nil {
		t.Fatal(err)
	}

	const object = `{"z":1,"b":{"c":2}}`
	for _, test := range []struct {
		command string
		fields  []string
	}{
		{"time-travel query --collection items", []string{"_id"}},
		{"time-travel query --collection items -o json", []string{"_id"}},
		{"time-travel query -o json", []string{"_id"}},
		{"diff -o json", []string{"_id", "document_key"}},
		{"undo --dry-run -o json --from-lsn " + strconv.FormatInt(edits.HeadLSN, 10), []string{"_id", "id"}},
	} {
		t.Run(test.command, func(t *testing.T) {
			stdout, stderr, err := invokeCLI(t, uri, append(strings.Fields(test.command), "-p", "shop", "-b", "edits")...)
			if err != nil {
				t.Fatalf("%v %s", err, stderr)
			}
			var compact bytes.Buffer
			if err := json.Compact(&compact, []byte(stdout)); err != nil {
				t.Fatalf("%v:\n%s", err, stdout)
			}
			for _, field := range test.fields {
				if want := `"` + field + `":` + object; !strings.Contains(compact.String(), want) {
					t.Errorf("want %s in:\n%s", want, compact.String())
				}
			}
			if strings.Contains(compact.String(), `"Key":`) {
				t.Errorf("Go's internal structure is shown:\n%s", compact.String())
			}
		})
	}
}
