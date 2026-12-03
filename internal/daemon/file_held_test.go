package daemon

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"testing"

	"github.com/gameap/gameap/internal/domain"
	"github.com/gameap/gameap/internal/files"
	"github.com/gameap/gameap/internal/transfers"
	"github.com/gameap/gameap/pkg/proto"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	heldNodeID   uint64 = 91
	heldWorkPath        = "/srv"
	heldDir             = "/srv/servers/a"
	heldFile            = "/srv/servers/a/server.cfg"
)

// heldRoute is how a request of the panel reaches the daemon session.
type heldRoute struct {
	name string
	// remote dispatches the request to the instance that holds the session,
	// through the real file dispatcher.
	remote bool
	// fileTransfer is the file_transfer capability of the node: with it a
	// whole file is downloaded by a download task, without it in chunks.
	fileTransfer bool
}

var (
	heldLocal             = heldRoute{name: "local"}
	heldLocalFileTransfer = heldRoute{name: "local_file_transfer", fileTransfer: true}
	heldRemote            = heldRoute{name: "remote", remote: true}
)

// refuseEveryRequest makes the daemon behind gateway answer the way it answers
// a request into a held game server directory: a failed response carrying the
// text, or, for a download task, the error the gateway makes of one. A hash
// succeeds, with the text as the error of every file.
func refuseEveryRequest(gateway *fakeFileGateway, refusal string) {
	gateway.mu.Lock()
	defer gateway.mu.Unlock()

	gateway.requestFileList = func(context.Context, uint64, string, bool, string) (*proto.FileListResponse, error) {
		return &proto.FileListResponse{Success: false, Error: refusal}, nil
	}
	gateway.requestFileRead = func(context.Context, uint64, string, int64, int64) (*proto.FileReadResponse, error) {
		return &proto.FileReadResponse{Success: false, Error: refusal}, nil
	}
	gateway.requestFileOp = func(
		_ context.Context, _ uint64, req *proto.FileOperationRequest,
	) (*proto.FileOperationResponse, error) {
		if req.GetOperation() != proto.FileOperationType_FILE_OPERATION_TYPE_HASH {
			return &proto.FileOperationResponse{Success: false, Error: refusal}, nil
		}

		hashes := make([]*proto.FileHash, 0, len(req.GetHashParams().GetPaths()))
		for _, p := range req.GetHashParams().GetPaths() {
			hashes = append(hashes, &proto.FileHash{Path: p, Error: refusal})
		}

		return &proto.FileOperationResponse{
			Success: true,
			Result: &proto.FileOperationResponse_HashResult{HashResult: &proto.HashResult{
				Algorithm: req.GetHashParams().GetAlgorithm(),
				Hashes:    hashes,
			}},
		}, nil
	}
	gateway.requestDownloadTask = func(context.Context, uint64, string, string) error {
		return errors.New(refusal)
	}
}

func newHeldDirFileService(t *testing.T, route heldRoute, refusal string) *FileService {
	t.Helper()

	logger := slog.New(slog.DiscardHandler)
	registry := newFakeConnectionChecker()

	if route.remote {
		owner := setupDispatcher(t)
		refuseEveryRequest(owner.gateway, refusal)
		owner.registry.setConnected(heldNodeID, true)
		registry.connectedAnywhere[heldNodeID] = true

		return NewFileService(
			&fakeFileGateway{}, registry, owner.dispatcher, owner.storage, transfers.NewRegistry(), logger,
		)
	}

	gateway := &fakeFileGateway{}
	refuseEveryRequest(gateway, refusal)
	registry.setConnected(heldNodeID, true)

	if route.fileTransfer {
		registry.capabilities[heldNodeID] = map[string]bool{capabilityFileTransfer: true}
	}

	return NewFileService(
		gateway, registry, &fakeFileDispatcher{}, files.NewInMemoryFileManager(), transfers.NewRegistry(), logger,
	)
}

type heldRequest func(ctx context.Context, s *FileService, node *domain.Node) (io.ReadCloser, error)

func noStream(err error) (io.ReadCloser, error) {
	return nil, err
}

// TestFileService_requestsIntoAHeldServerDirAreBusy covers the requests the
// file manager reads with (list, read, stat, hash, copy, download task, chunked
// and ranged reads) and the other file operations, on each route they take. The
// daemon refuses them all while a container installation holds the server
// directory, and the panel must answer 409 for both wordings of the refusal.
func TestFileService_requestsIntoAHeldServerDirAreBusy(t *testing.T) {
	t.Parallel()

	var (
		listDir heldRequest = func(ctx context.Context, s *FileService, node *domain.Node) (io.ReadCloser, error) {
			_, err := s.ReadDir(ctx, node, heldDir)

			return noStream(err)
		}
		listTree heldRequest = func(ctx context.Context, s *FileService, node *domain.Node) (io.ReadCloser, error) {
			_, err := s.ReadDirRecursive(ctx, node, heldDir)

			return noStream(err)
		}
		readFile heldRequest = func(ctx context.Context, s *FileService, node *domain.Node) (io.ReadCloser, error) {
			_, err := s.Download(ctx, node, heldFile)

			return noStream(err)
		}
		stat heldRequest = func(ctx context.Context, s *FileService, node *domain.Node) (io.ReadCloser, error) {
			_, err := s.GetFileInfo(ctx, node, heldFile)

			return noStream(err)
		}
		copyOut heldRequest = func(ctx context.Context, s *FileService, node *domain.Node) (io.ReadCloser, error) {
			return noStream(s.Copy(ctx, node, heldFile, "/srv/servers/b/server.cfg"))
		}
		move heldRequest = func(ctx context.Context, s *FileService, node *domain.Node) (io.ReadCloser, error) {
			return noStream(s.Move(ctx, node, heldFile, "/srv/servers/a/server.cfg.bak"))
		}
		remove heldRequest = func(ctx context.Context, s *FileService, node *domain.Node) (io.ReadCloser, error) {
			return noStream(s.Remove(ctx, node, heldFile, false))
		}
		mkdir heldRequest = func(ctx context.Context, s *FileService, node *domain.Node) (io.ReadCloser, error) {
			return noStream(s.MkDir(ctx, node, "/srv/servers/a/cfg", OwnerOptions{}))
		}
		chmod heldRequest = func(ctx context.Context, s *FileService, node *domain.Node) (io.ReadCloser, error) {
			return noStream(s.Chmod(ctx, node, heldFile, 0o644))
		}
		hash heldRequest = func(ctx context.Context, s *FileService, node *domain.Node) (io.ReadCloser, error) {
			result, err := s.Hash(
				ctx, node, []string{heldFile, "/srv/servers/a/cfg/motd.txt"}, proto.HashAlgorithm_HASH_ALGORITHM_SHA256,
			)
			if result != nil {
				return nil, errors.Errorf("a hash refused for every file must fail as a whole, got %v", result)
			}

			return noStream(err)
		}
		download heldRequest = func(ctx context.Context, s *FileService, node *domain.Node) (io.ReadCloser, error) {
			return s.DownloadStream(ctx, node, heldFile)
		}
		downloadRange heldRequest = func(ctx context.Context, s *FileService, node *domain.Node) (io.ReadCloser, error) {
			return s.DownloadStreamRange(ctx, node, heldFile, 10, 100)
		}
	)

	tests := []struct {
		name    string
		route   heldRoute
		request heldRequest
		// streamed is a request that opens a stream and fails once it is
		// read. The handlers stat the file first, and that stat answers 409.
		streamed  bool
		wantOp    string
		wantError string
	}{
		{name: "file_list", route: heldLocal, request: listDir, wantOp: "file list", wantError: "file is busy"},
		{name: "file_list", route: heldRemote, request: listDir, wantOp: "file list", wantError: "file is busy"},
		{name: "file_tree", route: heldLocal, request: listTree, wantOp: "file list", wantError: "file is busy"},
		{name: "file_tree", route: heldRemote, request: listTree, wantOp: "file list", wantError: "file is busy"},
		{name: "read", route: heldLocal, request: readFile, wantOp: "file read", wantError: "file is busy"},
		{
			name: "read", route: heldRemote, request: readFile,
			wantOp: "file read", wantError: "dispatched file read: file is busy",
		},
		{name: "stat", route: heldLocal, request: stat, wantOp: "stat", wantError: "file is busy"},
		{name: "stat", route: heldRemote, request: stat, wantOp: "stat", wantError: "file is busy"},
		{name: "copy_out", route: heldLocal, request: copyOut, wantOp: "copy", wantError: "file is busy"},
		{name: "copy_out", route: heldRemote, request: copyOut, wantOp: "copy", wantError: "file is busy"},
		{name: "move", route: heldLocal, request: move, wantOp: "move", wantError: "file is busy"},
		{name: "move", route: heldRemote, request: move, wantOp: "move", wantError: "file is busy"},
		{name: "delete", route: heldLocal, request: remove, wantOp: "delete", wantError: "file is busy"},
		{name: "delete", route: heldRemote, request: remove, wantOp: "delete", wantError: "file is busy"},
		{name: "mkdir", route: heldLocal, request: mkdir, wantOp: "mkdir", wantError: "file is busy"},
		{name: "mkdir", route: heldRemote, request: mkdir, wantOp: "mkdir", wantError: "file is busy"},
		{name: "chmod", route: heldLocal, request: chmod, wantOp: "chmod", wantError: "file is busy"},
		{name: "chmod", route: heldRemote, request: chmod, wantOp: "chmod", wantError: "file is busy"},
		{name: "hash", route: heldLocal, request: hash, wantOp: "hash", wantError: "file is busy"},
		{name: "hash", route: heldRemote, request: hash, wantOp: "hash", wantError: "file is busy"},
		{
			name: "download_task", route: heldLocalFileTransfer, request: download,
			wantOp: "download task", wantError: "gateway download task: daemon file download task: file is busy",
		},
		{
			name: "download_task", route: heldRemote, request: download,
			wantOp: "download task", wantError: "remote download task: dispatched download task: file is busy",
		},
		{
			name: "chunked_download", route: heldLocal, request: download, streamed: true,
			wantOp: "file read", wantError: "file is busy",
		},
		{
			name: "ranged_download", route: heldLocal, request: downloadRange, streamed: true,
			wantOp: "file read", wantError: "file is busy",
		},
		{
			name: "ranged_download", route: heldRemote, request: downloadRange, streamed: true,
			wantOp: "file read", wantError: "dispatched ranged read: file is busy",
		},
	}

	for _, refusal := range daemonRefusalsOfHeldServerDir {
		for _, tt := range tests {
			t.Run(refusal.name+"/"+tt.name+"/"+tt.route.name, func(t *testing.T) {
				t.Parallel()

				// ARRANGE
				ctx := testContext(t)
				s := newHeldDirFileService(t, tt.route, refusal.text)

				// ACT
				stream, err := tt.request(ctx, s, testNode(uint(heldNodeID), heldWorkPath))
				if tt.streamed {
					require.NoError(t, err, "a chunked read fails once it is read, not when it is opened")
					require.NotNil(t, stream)

					_, err = io.ReadAll(stream)
					_ = stream.Close()
				} else {
					assert.Nil(t, stream, "no stream must be opened for a refused request")
				}

				// ASSERT
				require.Error(t, err)
				assert.ErrorIs(t, err, ErrFileBusy)

				var statusErr interface{ HTTPStatus() int }
				require.ErrorAs(t, err, &statusErr)
				assert.Equal(t, http.StatusConflict, statusErr.HTTPStatus(), "the API must answer 409")

				var fileErr *FileError
				require.ErrorAs(t, err, &fileErr)
				assert.Equal(t, tt.wantOp, fileErr.Op, "Op must name what the panel was doing")
				assert.Equal(t, refusal.text, fileErr.Detail, "raw daemon text must be kept for logs")
				assert.Equal(t, tt.wantError, err.Error(), "client-facing text must be the kind only")
			})
		}
	}
}
