// API Security Tests for OWASP API Security Top 10:2023.
// Category: API8:2023 — Security Misconfiguration (error messages that expose
// sensitive information).
// Reference: https://owasp.org/API-Security/editions/2023/en/0xa8-security-misconfiguration/
//
// The daemon tells why it refuses a file manager request in its own words,
// which can name paths on the node, and its owner refusal adds uids, a user
// and a chown command. While a container installation holds a game server
// directory, it refuses every request into that directory, reads included.
//
// These tests run the real router, handlers and file services against a
// gateway that answers as such a daemon, and pin that the file manager answers
// with the kind of failure only: 409 for a held directory on every endpoint
// that waits for the node but one, and the kind of each file's failure in a
// hash. Completing a chunked upload session answers a held directory with 500,
// because 409 there means that chunks are missing.

package api_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gameap/gameap/internal/daemon"
	"github.com/gameap/gameap/pkg/proto"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// refusingGateway answers like a daemon that refuses every request with
// refusal. A hash succeeds and holds what hashFile gives for each path: the
// daemon hashes what it can and reports every other file in its own words.
type refusingGateway struct {
	refusal  string
	hashFile func(path string) *proto.FileHash
}

func (g *refusingGateway) RequestFileList(
	context.Context, uint64, string, bool, string,
) (*proto.FileListResponse, error) {
	return &proto.FileListResponse{Success: false, Error: g.refusal}, nil
}

func (g *refusingGateway) RequestFileRead(
	context.Context, uint64, string, int64, int64,
) (*proto.FileReadResponse, error) {
	return &proto.FileReadResponse{Success: false, Error: g.refusal}, nil
}

func (g *refusingGateway) RequestFileWrite(
	context.Context, uint64, string, []byte, int32, bool, daemon.OwnerOptions,
) error {
	return errors.New(g.refusal)
}

func (g *refusingGateway) RequestFileOperation(
	_ context.Context, _ uint64, req *proto.FileOperationRequest,
) (*proto.FileOperationResponse, error) {
	if req.GetOperation() != proto.FileOperationType_FILE_OPERATION_TYPE_HASH {
		return &proto.FileOperationResponse{Success: false, Error: g.refusal}, nil
	}

	hashes := make([]*proto.FileHash, 0, len(req.GetHashParams().GetPaths()))
	for _, p := range req.GetHashParams().GetPaths() {
		hashes = append(hashes, g.hashFile(p))
	}

	return &proto.FileOperationResponse{
		Success: true,
		Result: &proto.FileOperationResponse_HashResult{HashResult: &proto.HashResult{
			Algorithm: req.GetHashParams().GetAlgorithm(),
			Hashes:    hashes,
		}},
	}, nil
}

func (g *refusingGateway) RequestFileUploadTask(
	context.Context, uint64, string, string, string, int64, int32, daemon.OwnerOptions,
) error {
	return errors.New(g.refusal)
}

func (g *refusingGateway) RequestFileDownloadTask(context.Context, uint64, string, string) error {
	return errors.New(g.refusal)
}

func (g *refusingGateway) RequestArchive(
	_ context.Context, _ uint64, req *proto.ArchiveRequest,
) (*proto.ArchiveResponse, error) {
	return &proto.ArchiveResponse{RequestId: req.GetRequestId(), Success: false, Error: g.refusal}, nil
}

func (g *refusingGateway) RequestArchiveCancel(uint64, string, string) error {
	return nil
}

func heldServerDirGateway(refusal string) *refusingGateway {
	return &refusingGateway{
		refusal: refusal,
		hashFile: func(path string) *proto.FileHash {
			return &proto.FileHash{Path: path, Error: refusal}
		},
	}
}

// nodeTexts are words of the daemon's refusals no answer of the file manager
// may carry.
//
//nolint:gochecknoglobals
var nodeTexts = []string{confinedServerDir, "/srv/gameap", "being installed", "uid", "chown"}

// heldServerDirRefusals are both wordings of the daemon's refusal of a held
// game server directory: the current one and the one of the development
// builds before it.
//
//nolint:gochecknoglobals
var heldServerDirRefusals = []struct {
	name string
	text string
}{
	{
		name: "current_wording",
		text: confinedServerDir + ": the game server directory is being installed, " +
			"try again once the installation is over",
	},
	{
		name: "earlier_wording",
		text: confinedServerDir + ": the game server directory is being installed, " +
			"its files cannot be changed until the installation is over",
	},
}

// OWASP API8:2023 — Security Misconfiguration.
// Every endpoint of fileManagerEndpoints that waits for the node answers a
// held game server directory with 409 and "file is busy", for both wordings
// of the refusal. Packing and unpacking an archive are left out: they are
// accepted before the node is asked, and the refusal reaches the client in the
// archive.complete event. Completing a chunked upload session waits for the
// node too, but answers 500, see
// TestRouterSecurity_API8_FileManagerUploadCompletionAnswersAHeldServerDirWith500.
func TestRouterSecurity_API8_FileManagerAnswersAHeldServerDirWithConflict(t *testing.T) {
	t.Parallel()

	for _, refusal := range heldServerDirRefusals {
		for _, endpoint := range fileManagerEndpoints {
			if endpoint.name == "archive" || endpoint.name == "extract" {
				continue
			}

			t.Run(refusal.name+"/"+endpoint.name, func(t *testing.T) {
				t.Parallel()

				// ARRANGE
				env := setupFileManagerTest(t, heldServerDirGateway(refusal.text))
				token := issuePASETOToken(t, env, env.fixtures.RegularUser)

				req := endpoint.request(t, fmt.Sprintf("/api/file-manager/%d", env.fixtures.Server1.ID))
				req.Header.Set("Authorization", "Bearer "+token)

				// ACT
				resp := doRequestRaw(t, env, req)

				// ASSERT
				require.Equal(t, http.StatusConflict, resp.Code, resp.Body.String())

				var body struct {
					Status   string `json:"status"`
					Error    string `json:"error"`
					HTTPCode int    `json:"http_code"`
				}
				require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &body), resp.Body.String())
				assert.Equal(t, "error", body.Status)
				assert.Equal(t, http.StatusConflict, body.HTTPCode)
				assert.True(t, strings.HasSuffix(body.Error, "file is busy"),
					"the client must be told that the file is busy, got %q", body.Error)

				for _, nodeText := range nodeTexts {
					assert.NotContains(t, resp.Body.String(), nodeText, "the answer must not carry the node's words")
				}
			})
		}
	}
}

// OWASP API8:2023 — Security Misconfiguration.
// Completing a chunked upload session sends the file to the node, which
// refuses a held game server directory. On this endpoint 409 means that chunks
// are missing, and the file manager uploads them again on it, so a filesystem
// failure the node reports answers 500 here (upload.wrapDispatchError),
// without the node's words.
func TestRouterSecurity_API8_FileManagerUploadCompletionAnswersAHeldServerDirWith500(t *testing.T) {
	t.Parallel()

	for _, refusal := range heldServerDirRefusals {
		t.Run(refusal.name, func(t *testing.T) {
			t.Parallel()

			// ARRANGE
			env := setupFileManagerTest(t, heldServerDirGateway(refusal.text))
			token := issuePASETOToken(t, env, env.fixtures.RegularUser)

			content := []byte("hostname test")
			checksum := sha256.Sum256(content)

			sessionsURL := fmt.Sprintf("/api/file-manager/%d/upload/sessions", env.fixtures.Server1.ID)

			created := doRequestWithBody(t, env, http.MethodPost, sessionsURL, token, fmt.Appendf(nil,
				`{"path":"cstrike","filename":"server.cfg","total_size":%d,"expected_checksum":%q}`,
				len(content), hex.EncodeToString(checksum[:]),
			))
			require.Equal(t, http.StatusCreated, created.Code, created.Body.String())

			var session struct {
				UploadID string `json:"upload_id"`
			}
			require.NoError(t, json.Unmarshal(created.Body.Bytes(), &session))
			require.NotEmpty(t, session.UploadID)

			chunk := httptest.NewRequest(http.MethodPut, sessionsURL+"/"+session.UploadID+"/chunks/0", bytes.NewReader(content))
			chunk.Header.Set("Authorization", "Bearer "+token)
			require.Equal(t, http.StatusNoContent, doRequestRaw(t, env, chunk).Code)

			// ACT
			resp := doRequestWithBody(t, env, http.MethodPost, sessionsURL+"/"+session.UploadID+"/complete", token, nil)

			// ASSERT
			require.Equal(t, http.StatusInternalServerError, resp.Code, resp.Body.String())

			var body struct {
				Status   string `json:"status"`
				HTTPCode int    `json:"http_code"`
			}
			require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &body), resp.Body.String())
			assert.Equal(t, "error", body.Status)
			assert.Equal(t, http.StatusInternalServerError, body.HTTPCode)

			for _, nodeText := range nodeTexts {
				assert.NotContains(t, resp.Body.String(), nodeText, "the answer must not carry the node's words")
			}
		})
	}
}

// OWASP API8:2023 — Security Misconfiguration.
// The daemon reports each file it could not hash in its own words inside a
// successful answer. A hash tells the client the kind of each failure only,
// and the hash of every file the daemon could hash.
func TestRouterSecurity_API8_FileManagerHashTellsTheKindOfFailureOnly(t *testing.T) {
	t.Parallel()

	// ARRANGE
	daemonAnswers := map[string]*proto.FileHash{
		"cstrike/server.cfg":  {Hash: "aa", Size: 3},
		"cstrike/missing.cfg": {Error: "lstatat cstrike/missing.cfg: no such file or directory"},
		"cstrike/secret.cfg": {Error: `permission denied: the game server directory does not belong to the user ` +
			`the game server runs as: "` + confinedServerDir + `" belongs to uid 0, and the game server runs as ` +
			`gameap, uid 1002. Make sure it is the directory of this game server, then install the game server ` +
			`again, or see what in it is not of uid 1002 with: find "/srv/gameap/` + confinedServerDir + `" ! -user ` +
			`1002, and run: chown -R 1002:1002 "/srv/gameap/` + confinedServerDir + `"`},
		"cstrike/pipe":  {Error: "not a regular file"},
		"cstrike/x.bin": {Error: "work directory unavailable: open /srv/gameap: permission denied"},
		"cstrike/held.db": {Error: confinedServerDir + ": the game server directory is being installed, " +
			"try again once the installation is over"},
	}

	gateway := &refusingGateway{
		refusal: "unexpected request",
		hashFile: func(path string) *proto.FileHash {
			answer, ok := daemonAnswers[strings.TrimPrefix(path, confinedServerDir+"/")]
			if !ok {
				return &proto.FileHash{Path: path, Error: "unexpected path " + path}
			}

			return &proto.FileHash{Path: path, Hash: answer.GetHash(), Size: answer.GetSize(), Error: answer.GetError()}
		},
	}

	env := setupFileManagerTest(t, gateway)
	token := issuePASETOToken(t, env, env.fixtures.RegularUser)

	req := jsonPost(fmt.Sprintf("/api/file-manager/%d/hash", env.fixtures.Server1.ID),
		`{"disk":"server","algorithm":"sha256","paths":`+
			`["cstrike/server.cfg","cstrike/missing.cfg","cstrike/secret.cfg","cstrike/pipe","cstrike/x.bin",`+
			`"cstrike/held.db"]}`)
	req.Header.Set("Authorization", "Bearer "+token)

	// ACT
	resp := doRequestRaw(t, env, req)

	// ASSERT
	require.Equal(t, http.StatusOK, resp.Code, resp.Body.String())

	var body struct {
		Algorithm string `json:"algorithm"`
		Items     []struct {
			Path  string `json:"path"`
			Hash  string `json:"hash"`
			Size  uint64 `json:"size"`
			Error string `json:"error"`
		} `json:"items"`
	}
	require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &body), resp.Body.String())
	assert.Equal(t, "sha256", body.Algorithm)
	require.Len(t, body.Items, 6)

	type item struct {
		path, hash string
		size       uint64
		error      string
	}

	got := make([]item, 0, len(body.Items))
	for _, i := range body.Items {
		got = append(got, item{path: i.Path, hash: i.Hash, size: i.Size, error: i.Error})
	}

	assert.Equal(t, []item{
		{path: "cstrike/server.cfg", hash: "aa", size: 3},
		{path: "cstrike/missing.cfg", error: "file not found"},
		{path: "cstrike/secret.cfg", error: "permission denied"},
		{path: "cstrike/pipe", error: "not a regular file"},
		{path: "cstrike/x.bin", error: "file operation failed"},
		{path: "cstrike/held.db", error: "file is busy"},
	}, got)

	for _, nodeText := range nodeTexts {
		assert.NotContains(t, resp.Body.String(), nodeText, "the answer must not carry the node's words")
	}
}
