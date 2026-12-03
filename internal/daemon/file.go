package daemon

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"math"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/gameap/gameap/internal/domain"
	"github.com/gameap/gameap/internal/files"
	"github.com/gameap/gameap/internal/transfers"
	"github.com/gameap/gameap/pkg/idgen"
	"github.com/gameap/gameap/pkg/proto"
	"github.com/gameap/gameap/pkg/validation"
	"github.com/pkg/errors"
)

const (
	smallFileThreshold = 1 * 1024 * 1024 // 1MB
	chunkSize          = 64 * 1024       // 64KB
	// rangeChunkSize is what a ranged read asks for per round trip. It is much
	// larger than chunkSize because a range is how a multi-gigabyte download
	// resumes: at 64 KiB, finishing the last 20 GiB would take some 300 000
	// round trips and their latency would dwarf the transfer. The ceiling is
	// the gRPC message limit (GRPC_MAX_RECV_MSG_SIZE, 10 MiB by default), and
	// this leaves room for framing under a lowered one.
	rangeChunkSize         = 4 << 20 // 4MiB
	transferPrefix         = "transfers/"
	capabilityFileTransfer = "file_transfer"
	hashOp                 = "hash"
	s3PollInterval         = 200 * time.Millisecond
	initialPartTimeout     = 2 * time.Minute
)

type daemonNotConnectedError struct{}

func (e *daemonNotConnectedError) Error() string   { return "daemon not connected" }
func (e *daemonNotConnectedError) HTTPStatus() int { return http.StatusBadGateway }

var ErrDaemonNotConnected error = &daemonNotConnectedError{}

type FileService struct {
	gateway     FileGateway
	registry    ConnectionChecker
	dispatcher  FileDispatcher
	storage     files.StreamFileManager
	transferReg *transfers.Registry
	logger      *slog.Logger
}

func NewFileService(
	gateway FileGateway,
	registry ConnectionChecker,
	dispatcher FileDispatcher,
	storage files.StreamFileManager,
	transferReg *transfers.Registry,
	logger *slog.Logger,
) *FileService {
	if logger == nil {
		logger = slog.Default()
	}

	return &FileService{
		gateway:     gateway,
		registry:    registry,
		dispatcher:  dispatcher,
		storage:     storage,
		transferReg: transferReg,
		logger:      logger,
	}
}

func (s *FileService) resolveRoute(nodeID uint64) (local bool, err error) {
	if s.registry.IsConnected(nodeID) {
		return true, nil
	}

	if !s.registry.IsConnectedAnywhere(nodeID) {
		return false, ErrDaemonNotConnected
	}

	return false, nil
}

func (s *FileService) ReadDir(
	ctx context.Context,
	node *domain.Node,
	directory string,
) ([]*FileInfo, error) {
	return s.readDir(ctx, node, directory, false)
}

func (s *FileService) ReadDirRecursive(
	ctx context.Context,
	node *domain.Node,
	directory string,
) ([]*FileInfo, error) {
	return s.readDir(ctx, node, directory, true)
}

func (s *FileService) readDir(
	ctx context.Context,
	node *domain.Node,
	directory string,
	recursive bool,
) ([]*FileInfo, error) {
	nodeID := uint64(node.ID)
	relDir := stripWorkPath(node.WorkPath, directory)

	local, err := s.resolveRoute(nodeID)
	if err != nil {
		return nil, err
	}

	var resp *proto.FileListResponse
	if local {
		resp, err = s.gateway.RequestFileList(ctx, nodeID, relDir, recursive, "")
	} else {
		resp, err = s.dispatcher.DispatchFileList(ctx, nodeID, relDir, recursive, "")
	}
	if err != nil {
		return nil, errors.WithMessage(err, "file list request")
	}

	if !resp.Success {
		if ferr := daemonFileError("file list", resp.Error); ferr != nil {
			return nil, ferr
		}

		return nil, errors.Errorf("file list failed: %s", resp.Error)
	}

	result := make([]*FileInfo, 0, len(resp.Files))
	for _, f := range resp.Files {
		result = append(result, protoFileStatToFileInfo(f))
	}

	return result, nil
}

// Download reads the whole file into memory. DownloadLimited bounds the
// read; DownloadStream avoids buffering the file altogether.
func (s *FileService) Download(ctx context.Context, node *domain.Node, filePath string) ([]byte, error) {
	return s.DownloadLimited(ctx, node, filePath, 0)
}

// DownloadLimited reads at most limit bytes from the start of the file
// (0 = the whole file). A caller with a size cap asks for cap+1 bytes: the
// answer tells whether the file exceeds the cap without the rest of it ever
// being buffered.
func (s *FileService) DownloadLimited(
	ctx context.Context,
	node *domain.Node,
	filePath string,
	limit uint64,
) ([]byte, error) {
	return s.DownloadRange(ctx, node, filePath, 0, limit)
}

// DownloadRange reads at most limit bytes starting at offset (limit 0 = to the
// end of the file). It is how a caller reads a file the inline cap will not let
// it take in one piece: the window, not the file, is what has to fit.
//
// The daemon has taken an offset on this path all along — both routes carried a
// hard-coded 0 — so nothing on the node had to change for this.
func (s *FileService) DownloadRange(
	ctx context.Context,
	node *domain.Node,
	filePath string,
	offset uint64,
	limit uint64,
) ([]byte, error) {
	nodeID := uint64(node.ID)
	relPath := stripWorkPath(node.WorkPath, filePath)
	length := int64(min(limit, math.MaxInt64))
	start := int64(min(offset, math.MaxInt64))

	local, err := s.resolveRoute(nodeID)
	if err != nil {
		return nil, err
	}

	if local {
		resp, readErr := s.gateway.RequestFileRead(ctx, nodeID, relPath, start, length)
		if readErr != nil {
			return nil, errors.WithMessage(readErr, "file read request")
		}

		if !resp.Success {
			if ferr := daemonFileError("file read", resp.Error); ferr != nil {
				return nil, ferr
			}

			return nil, errors.Errorf("file read failed: %s", resp.Error)
		}

		return resp.Content, nil
	}

	result, err := s.dispatcher.DispatchFileRead(ctx, nodeID, relPath, start, length)
	if err != nil {
		return nil, errors.WithMessage(err, "dispatched file read")
	}

	if result.Content != nil {
		return result.Content, nil
	}

	data, err := s.storage.Read(ctx, result.StoragePath)
	if err != nil {
		return nil, errors.WithMessage(err, "reading transferred file from storage")
	}
	_ = s.storage.Delete(context.Background(), result.StoragePath)

	return data, nil
}

func (s *FileService) DownloadStream(
	ctx context.Context,
	node *domain.Node,
	filePath string,
) (io.ReadCloser, error) {
	nodeID := uint64(node.ID)
	relPath := stripWorkPath(node.WorkPath, filePath)

	local, err := s.resolveRoute(nodeID)
	if err != nil {
		return nil, err
	}

	if local {
		return s.downloadStreamLocal(ctx, nodeID, relPath)
	}

	return s.downloadStreamRemote(ctx, nodeID, relPath)
}

// DownloadStreamRange streams at most length bytes starting at offset
// (length 0 = to the end of the file).
//
// Unlike DownloadStream it always reads in chunks, on both routes, and never
// uses the transfer task the plain stream prefers: FileDownloadTask carries no
// start offset, so serving a range through it would mean pulling everything
// before the offset off the node and discarding it — the exact transfer a
// resumed download exists to avoid.
func (s *FileService) DownloadStreamRange(
	ctx context.Context,
	node *domain.Node,
	filePath string,
	offset uint64,
	length uint64,
) (io.ReadCloser, error) {
	nodeID := uint64(node.ID)
	relPath := stripWorkPath(node.WorkPath, filePath)

	local, err := s.resolveRoute(nodeID)
	if err != nil {
		return nil, err
	}

	start := int64(min(offset, math.MaxInt64))
	remaining := int64(min(length, math.MaxInt64))

	return s.chunkedRange(ctx, nodeID, relPath, start, remaining, local), nil
}

// chunkedRange is the reader behind DownloadStreamRange: one chunk-sized read
// per turn, from whichever route owns the daemon session, until the window is
// full or the node answers short.
func (s *FileService) chunkedRange(
	ctx context.Context, nodeID uint64, path string, offset, remaining int64, local bool,
) io.ReadCloser {
	pr, pw := io.Pipe()
	// remaining == 0 means "to the end"; anything else counts down to zero.
	unbounded := remaining == 0

	go func() {
		defer pw.Close()

		for unbounded || remaining > 0 {
			select {
			case <-ctx.Done():
				pw.CloseWithError(ctx.Err())

				return
			default:
			}

			want := int64(rangeChunkSize)
			if !unbounded && remaining < want {
				want = remaining
			}

			content, err := s.readChunk(ctx, nodeID, path, offset, want, local)
			if err != nil {
				pw.CloseWithError(err)

				return
			}

			if len(content) == 0 {
				return
			}

			if _, err := pw.Write(content); err != nil {
				return
			}

			offset += int64(len(content))
			if !unbounded {
				remaining -= int64(len(content))
			}

			// A short answer is the end of the file: the node had less than
			// the window asked for.
			if int64(len(content)) < want {
				return
			}
		}
	}()

	return pr
}

// readChunk reads one window through whichever route owns the session. The
// remote route may stage a large answer in storage instead of inlining it;
// at chunk size that is unusual, but it costs nothing to honour.
func (s *FileService) readChunk(
	ctx context.Context, nodeID uint64, path string, offset, length int64, local bool,
) ([]byte, error) {
	if local {
		resp, err := s.gateway.RequestFileRead(ctx, nodeID, path, offset, length)
		if err != nil {
			return nil, errors.WithMessage(err, "gateway ranged read")
		}

		if !resp.Success {
			if readErr := daemonFileError("file read", resp.Error); readErr != nil {
				return nil, readErr
			}

			return nil, errors.Errorf("gateway ranged read: %s", resp.Error)
		}

		return resp.Content, nil
	}

	result, err := s.dispatcher.DispatchFileRead(ctx, nodeID, path, offset, length)
	if err != nil {
		return nil, errors.WithMessage(err, "dispatched ranged read")
	}

	if result.Content != nil {
		return result.Content, nil
	}

	content, err := s.storage.Read(ctx, result.StoragePath)
	if err != nil {
		return nil, errors.WithMessage(err, "reading transferred range from storage")
	}
	_ = s.storage.Delete(context.Background(), result.StoragePath)

	return content, nil
}

func (s *FileService) downloadStreamLocal(ctx context.Context, nodeID uint64, path string) (io.ReadCloser, error) {
	if !s.registry.HasCapability(nodeID, capabilityFileTransfer) {
		return s.downloadStreamLocalChunked(ctx, nodeID, path), nil
	}

	transferID := idgen.New()
	state := s.transferReg.Register(transferID)

	go func() {
		if err := s.gateway.RequestFileDownloadTask(ctx, nodeID, transferID, path); err != nil {
			state.SetError(errors.WithMessage(classifyFileError("download task", err), "daemon file download task"))

			return
		}
		state.Complete()
	}()

	waitCtx, waitCancel := context.WithTimeout(ctx, initialPartTimeout)
	defer waitCancel()

	available, err := state.WaitForPart(waitCtx, 0)
	if err != nil {
		s.transferReg.Unregister(transferID)

		return nil, errors.WithMessage(err, "gateway download task")
	}
	if !available {
		s.transferReg.Unregister(transferID)

		return io.NopCloser(bytes.NewReader(nil)), nil
	}

	pr, pw := io.Pipe()

	go func() {
		defer pw.Close()

		for partNum := 0; ; partNum++ {
			avail, waitErr := state.WaitForPart(ctx, partNum)
			if waitErr != nil {
				pw.CloseWithError(waitErr)

				return
			}
			if !avail {
				return
			}

			partPath := transfers.TransferPartPath(transferID, partNum)

			reader, readErr := s.storage.ReadStream(ctx, partPath)
			if readErr != nil {
				s.logger.Error("failed to read transfer part",
					"transfer_id", transferID, "part", partNum, "error", readErr)
				pw.CloseWithError(errors.Wrapf(readErr, "read part %d", partNum))

				return
			}

			if _, copyErr := io.Copy(pw, reader); copyErr != nil {
				_ = reader.Close()
				s.logger.Error("failed to stream part to pipe",
					"transfer_id", transferID, "part", partNum, "error", copyErr)
				pw.CloseWithError(errors.Wrapf(copyErr, "stream part %d", partNum))

				return
			}
			_ = reader.Close()

			if delErr := s.storage.Delete(ctx, partPath); delErr != nil {
				s.logger.Warn("failed to delete consumed part",
					"transfer_id", transferID, "part", partNum, "error", delErr)
			}
		}
	}()

	return &chunkedCleanupReadCloser{
		ReadCloser:  pr,
		transferID:  transferID,
		storage:     s.storage,
		transferReg: s.transferReg,
		logger:      s.logger,
	}, nil
}

func (s *FileService) downloadStreamLocalChunked(
	ctx context.Context, nodeID uint64, path string,
) io.ReadCloser {
	pr, pw := io.Pipe()

	go func() {
		defer pw.Close()

		var offset int64

		for {
			select {
			case <-ctx.Done():
				pw.CloseWithError(ctx.Err())

				return
			default:
			}

			resp, err := s.gateway.RequestFileRead(ctx, nodeID, path, offset, int64(chunkSize))
			if err != nil {
				pw.CloseWithError(errors.WithMessage(err, "gateway chunked read"))

				return
			}

			if !resp.Success {
				readErr := daemonFileError("file read", resp.Error)
				if readErr == nil {
					readErr = errors.Errorf("gateway chunked read: %s", resp.Error)
				}
				pw.CloseWithError(readErr)

				return
			}

			if len(resp.Content) == 0 {
				return
			}

			if _, err := pw.Write(resp.Content); err != nil {
				return
			}

			offset += int64(len(resp.Content))

			if int64(len(resp.Content)) < int64(chunkSize) {
				return
			}
		}
	}()

	return pr
}

func (s *FileService) downloadStreamRemote(ctx context.Context, nodeID uint64, path string) (io.ReadCloser, error) {
	transferID := idgen.New()

	errCh := make(chan error, 1)
	go func() {
		if err := s.dispatcher.DispatchDownloadTask(ctx, nodeID, transferID, path); err != nil {
			errCh <- errors.WithMessage(classifyFileError("download task", err), "dispatched download task")

			return
		}
		s.writeSentinelIfMissing(ctx, transferID)
	}()

	waitCtx, waitCancel := context.WithTimeout(ctx, initialPartTimeout)
	defer waitCancel()

	available, err := s.waitForPartS3(waitCtx, transferID, 0, errCh)
	if err != nil {
		return nil, errors.WithMessage(err, "remote download task")
	}
	if !available {
		return io.NopCloser(bytes.NewReader(nil)), nil
	}

	pr, pw := io.Pipe()

	go func() {
		defer pw.Close()

		for partNum := 0; ; partNum++ {
			avail, waitErr := s.waitForPartS3(ctx, transferID, partNum, errCh)
			if waitErr != nil {
				pw.CloseWithError(waitErr)

				return
			}
			if !avail {
				return
			}

			partPath := transfers.TransferPartPath(transferID, partNum)

			reader, readErr := s.storage.ReadStream(ctx, partPath)
			if readErr != nil {
				s.logger.Error("failed to read remote transfer part",
					"transfer_id", transferID, "part", partNum, "error", readErr)
				pw.CloseWithError(errors.Wrapf(readErr, "read part %d", partNum))

				return
			}

			if _, copyErr := io.Copy(pw, reader); copyErr != nil {
				_ = reader.Close()
				s.logger.Error("failed to stream remote part to pipe",
					"transfer_id", transferID, "part", partNum, "error", copyErr)
				pw.CloseWithError(errors.Wrapf(copyErr, "stream part %d", partNum))

				return
			}
			_ = reader.Close()

			if delErr := s.storage.Delete(ctx, partPath); delErr != nil {
				s.logger.Warn("failed to delete consumed remote part",
					"transfer_id", transferID, "part", partNum, "error", delErr)
			}
		}
	}()

	return &remoteCleanupReadCloser{
		ReadCloser: pr,
		transferID: transferID,
		storage:    s.storage,
		logger:     s.logger,
	}, nil
}

func (s *FileService) waitForPartS3(
	ctx context.Context,
	transferID string,
	partNum int,
	errCh <-chan error,
) (bool, error) {
	partPath := transfers.TransferPartPath(transferID, partNum)
	donePath := transfers.TransferDonePath(transferID)

	for {
		select {
		case err := <-errCh:
			return false, err
		default:
		}

		if s.storage.Exists(ctx, partPath) {
			return true, nil
		}

		if s.storage.Exists(ctx, donePath) {
			doneInfo, err := s.readSentinel(ctx, donePath)
			if err != nil {
				return false, errors.WithMessage(err, "reading transfer sentinel")
			}
			if !doneInfo.Success {
				if ferr := daemonFileError("remote transfer", doneInfo.Error); ferr != nil {
					return false, ferr
				}

				return false, errors.Errorf("transfer failed on remote: %s", doneInfo.Error)
			}

			return false, nil
		}

		select {
		case <-time.After(s3PollInterval):
		case <-ctx.Done():
			return false, ctx.Err()
		case err := <-errCh:
			return false, err
		}
	}
}

func (s *FileService) writeSentinelIfMissing(ctx context.Context, transferID string) {
	donePath := transfers.TransferDonePath(transferID)
	if s.storage.Exists(ctx, donePath) {
		return
	}

	info := transfers.DoneInfo{Success: true, TotalParts: 0}

	data, err := json.Marshal(info)
	if err != nil {
		s.logger.Error("failed to marshal fallback sentinel", "transfer_id", transferID, "error", err)

		return
	}

	if writeErr := s.storage.Write(ctx, donePath, data); writeErr != nil {
		s.logger.Error("failed to write fallback sentinel", "transfer_id", transferID, "error", writeErr)
	}
}

func (s *FileService) readSentinel(ctx context.Context, path string) (*transfers.DoneInfo, error) {
	data, err := s.storage.Read(ctx, path)
	if err != nil {
		return nil, errors.Wrap(err, "read sentinel file")
	}

	var info transfers.DoneInfo
	if err := json.Unmarshal(data, &info); err != nil {
		return nil, errors.Wrap(err, "parse sentinel JSON")
	}

	return &info, nil
}

func (s *FileService) Upload(
	ctx context.Context,
	node *domain.Node,
	filePath string,
	content []byte,
	perms os.FileMode,
	owner OwnerOptions,
) error {
	nodeID := uint64(node.ID)
	relPath := stripWorkPath(node.WorkPath, filePath)
	mode := int32(perms & 0x1FF)

	local, err := s.resolveRoute(nodeID)
	if err != nil {
		return errors.WithMessage(err, "Upload: failed to resolve route")
	}

	if local {
		return classifyFileError(
			"file write", s.gateway.RequestFileWrite(ctx, nodeID, relPath, content, mode, true, owner),
		)
	}

	return classifyFileError(
		"file write", s.dispatcher.DispatchFileWrite(ctx, nodeID, relPath, content, mode, true, owner),
	)
}

func (s *FileService) UploadStreamPrepared(
	ctx context.Context,
	node *domain.Node,
	filePath string,
	transferID string,
	checksum string,
	totalSize uint64,
	owner OwnerOptions,
) error {
	nodeID := uint64(node.ID)
	relPath := stripWorkPath(node.WorkPath, filePath)

	local, err := s.resolveRoute(nodeID)
	if err != nil {
		return errors.WithMessage(err, "UploadStreamPrepared: failed to resolve route")
	}

	if local && s.registry.HasCapability(nodeID, capabilityFileTransfer) {
		if reqErr := s.gateway.RequestFileUploadTask(
			ctx, nodeID, transferID, relPath, checksum, safeUint64ToInt64(totalSize), 0, owner,
		); reqErr != nil {
			return errors.WithMessage(classifyFileError("upload task", reqErr), "upload task")
		}

		return nil
	}

	if dispatchErr := s.dispatcher.DispatchUploadTask(
		ctx, nodeID, transferID, relPath, 0, owner,
	); dispatchErr != nil {
		return errors.WithMessage(classifyFileError("upload task", dispatchErr), "dispatched upload task")
	}

	return nil
}

func (s *FileService) UploadStream(
	ctx context.Context,
	node *domain.Node,
	filePath string,
	r io.Reader,
	size uint64,
	perms os.FileMode,
	owner OwnerOptions,
) error {
	nodeID := uint64(node.ID)
	relPath := stripWorkPath(node.WorkPath, filePath)
	mode := int32(perms & 0x1FF)

	local, err := s.resolveRoute(nodeID)
	if err != nil {
		return err
	}

	if local && size > 0 && size <= uint64(smallFileThreshold) {
		content, readErr := io.ReadAll(r)
		if readErr != nil {
			return errors.Wrap(readErr, "reading upload content")
		}

		return classifyFileError(
			"file write", s.gateway.RequestFileWrite(ctx, nodeID, relPath, content, mode, true, owner),
		)
	}

	transferID := idgen.New()
	storagePath := transfers.TransferDataPath(transferID)

	hasher := sha256.New()
	teeReader := io.TeeReader(r, hasher)

	if err := s.storage.WriteStream(ctx, storagePath, teeReader); err != nil {
		return errors.Wrap(err, "writing upload to storage")
	}

	checksum := hex.EncodeToString(hasher.Sum(nil))

	if local && s.registry.HasCapability(nodeID, capabilityFileTransfer) {
		err := s.gateway.RequestFileUploadTask(
			ctx, nodeID, transferID, relPath, checksum, safeUint64ToInt64(size), mode, owner,
		)
		_ = s.storage.Delete(context.Background(), storagePath)

		if err != nil {
			return errors.WithMessage(classifyFileError("upload task", err), "upload task")
		}

		return nil
	}

	if err := s.dispatcher.DispatchUploadTask(
		ctx, nodeID, transferID, relPath, mode, owner,
	); err != nil {
		_ = s.storage.Delete(context.Background(), storagePath)

		return errors.WithMessage(classifyFileError("upload task", err), "dispatched upload task")
	}

	return nil
}

func (s *FileService) MkDir(
	ctx context.Context, node *domain.Node, directory string, owner OwnerOptions,
) error {
	return s.doFileOperation(ctx, node, &proto.FileOperationRequest{
		Operation: proto.FileOperationType_FILE_OPERATION_TYPE_MKDIR,
		Parameters: &proto.FileOperationRequest_MkdirParams{
			MkdirParams: &proto.MkdirParams{
				Path:      stripWorkPath(node.WorkPath, directory),
				Recursive: true,
				OwnerUser: owner.User,
				OwnerUid:  owner.UID,
				OwnerGid:  owner.GID,
			},
		},
	})
}

func (s *FileService) Copy(ctx context.Context, node *domain.Node, source, destination string) error {
	return s.doFileOperation(ctx, node, &proto.FileOperationRequest{
		Operation: proto.FileOperationType_FILE_OPERATION_TYPE_COPY,
		Parameters: &proto.FileOperationRequest_CopyParams{
			CopyParams: &proto.CopyParams{
				Source:      stripWorkPath(node.WorkPath, source),
				Destination: stripWorkPath(node.WorkPath, destination),
				Recursive:   true,
			},
		},
	})
}

func (s *FileService) Move(ctx context.Context, node *domain.Node, source, destination string) error {
	return s.doFileOperation(ctx, node, &proto.FileOperationRequest{
		Operation: proto.FileOperationType_FILE_OPERATION_TYPE_MOVE,
		Parameters: &proto.FileOperationRequest_MoveParams{
			MoveParams: &proto.MoveParams{
				Source:      stripWorkPath(node.WorkPath, source),
				Destination: stripWorkPath(node.WorkPath, destination),
			},
		},
	})
}

func (s *FileService) Remove(ctx context.Context, node *domain.Node, path string, recursive bool) error {
	return s.doFileOperation(ctx, node, &proto.FileOperationRequest{
		Operation: proto.FileOperationType_FILE_OPERATION_TYPE_DELETE,
		Parameters: &proto.FileOperationRequest_DeleteParams{
			DeleteParams: &proto.DeleteParams{
				Path:      stripWorkPath(node.WorkPath, path),
				Recursive: recursive,
			},
		},
	})
}

func (s *FileService) GetFileInfo(
	ctx context.Context,
	node *domain.Node,
	path string,
) (*FileDetails, error) {
	nodeID := uint64(node.ID)
	relPath := stripWorkPath(node.WorkPath, path)

	local, err := s.resolveRoute(nodeID)
	if err != nil {
		return nil, err
	}

	req := &proto.FileOperationRequest{
		Operation: proto.FileOperationType_FILE_OPERATION_TYPE_STAT,
		Parameters: &proto.FileOperationRequest_StatParams{
			StatParams: &proto.StatParams{
				Path: relPath,
			},
		},
	}

	var resp *proto.FileOperationResponse
	if local {
		resp, err = s.gateway.RequestFileOperation(ctx, nodeID, req)
	} else {
		resp, err = s.dispatcher.DispatchFileOperation(ctx, nodeID, req)
	}
	if err != nil {
		return nil, errors.WithMessage(err, "stat request")
	}

	if !resp.Success {
		if ferr := daemonFileError("stat", resp.Error); ferr != nil {
			return nil, ferr
		}

		return nil, errors.Errorf("stat failed: %s", resp.Error)
	}

	statResult := resp.GetStatResult()
	if statResult == nil {
		return nil, errors.New("stat returned no result")
	}

	return protoFileStatToDetails(statResult.Stat), nil
}

// Hash computes checksums of the given files on the daemon node. Paths are
// absolute panel-side paths; result entries carry daemon-relative paths.
// Directories are not expanded: they yield per-file errors inside the result
// while the call itself succeeds. A per-file error is the kind of failure
// alone, see hashFailures.
func (s *FileService) Hash(
	ctx context.Context,
	node *domain.Node,
	paths []string,
	algorithm proto.HashAlgorithm,
) (*proto.HashResult, error) {
	nodeID := uint64(node.ID)

	relPaths := make([]string, 0, len(paths))
	for _, p := range paths {
		relPaths = append(relPaths, stripWorkPath(node.WorkPath, p))
	}

	local, err := s.resolveRoute(nodeID)
	if err != nil {
		return nil, err
	}

	req := &proto.FileOperationRequest{
		Operation: proto.FileOperationType_FILE_OPERATION_TYPE_HASH,
		Parameters: &proto.FileOperationRequest_HashParams{
			HashParams: &proto.HashParams{
				Paths:     relPaths,
				Algorithm: algorithm,
			},
		},
	}

	var resp *proto.FileOperationResponse
	if local {
		resp, err = s.gateway.RequestFileOperation(ctx, nodeID, req)
	} else {
		resp, err = s.dispatcher.DispatchFileOperation(ctx, nodeID, req)
	}
	if err != nil {
		return nil, errors.WithMessage(err, "hash request")
	}

	if !resp.Success {
		return nil, errors.Errorf("hash failed: %s", resp.Error)
	}

	hashResult := resp.GetHashResult()
	if hashResult == nil {
		return nil, errors.New("hash returned no result")
	}

	return s.hashFailures(ctx, nodeID, hashResult)
}

// hashFailures keeps, of each file of result the daemon could not hash, the
// kind of failure alone, see FileError: the daemon's own text can name paths
// on the node, so it goes to the log instead. A hash the daemon refused for
// every file because the game server directory is being installed fails as a
// whole with ErrFileBusy, as every other request into that directory does.
func (s *FileService) hashFailures(
	ctx context.Context, nodeID uint64, result *proto.HashResult,
) (*proto.HashResult, error) {
	hashes := make([]*proto.FileHash, 0, len(result.GetHashes()))
	failures := make([]string, 0, len(result.GetHashes()))
	held := 0

	for _, fileHash := range result.GetHashes() {
		item := &proto.FileHash{Path: fileHash.GetPath(), Hash: fileHash.GetHash(), Size: fileHash.GetSize()}

		if msg := fileHash.GetError(); msg != "" {
			item.Error = hashFailure(msg).Error()
			failures = append(failures, fileHash.GetPath()+": "+msg)

			if isServerDirHeld(msg) {
				held++
			}
		}

		hashes = append(hashes, item)
	}

	if held > 0 && held == len(hashes) {
		return nil, &FileError{Op: hashOp, Err: ErrFileBusy, Detail: result.GetHashes()[0].GetError()}
	}

	if len(failures) > 0 {
		s.logger.WarnContext(ctx, "daemon could not hash files",
			slog.Uint64("node_id", nodeID), slog.Any("failures", failures))
	}

	return &proto.HashResult{Algorithm: result.GetAlgorithm(), Hashes: hashes}, nil
}

// hashFailure is the failure of one file of a hash, see hashNotRegularFile: a
// FileError of no recognised cause where the panel does not know the daemon's
// text.
func hashFailure(msg string) error {
	if msg == hashNotRegularFile {
		return &FileError{Op: hashOp, Err: ErrNotRegularFile, Detail: msg}
	}

	if ferr := daemonFileError(hashOp, msg); ferr != nil {
		return ferr
	}

	return &FileError{Op: hashOp, Detail: msg}
}

func (s *FileService) Chmod(ctx context.Context, node *domain.Node, path string, perm uint32) error {
	return s.doFileOperation(ctx, node, &proto.FileOperationRequest{
		Operation: proto.FileOperationType_FILE_OPERATION_TYPE_CHMOD,
		Parameters: &proto.FileOperationRequest_ChmodParams{
			ChmodParams: &proto.ChmodParams{
				Path: stripWorkPath(node.WorkPath, path),
				Mode: int32(perm & 0x1FF),
			},
		},
	})
}

func (s *FileService) doFileOperation(
	ctx context.Context,
	node *domain.Node,
	req *proto.FileOperationRequest,
) error {
	nodeID := uint64(node.ID)

	local, err := s.resolveRoute(nodeID)
	if err != nil {
		return err
	}

	var resp *proto.FileOperationResponse
	if local {
		resp, err = s.gateway.RequestFileOperation(ctx, nodeID, req)
	} else {
		resp, err = s.dispatcher.DispatchFileOperation(ctx, nodeID, req)
	}
	if err != nil {
		return errors.WithMessage(err, "file operation")
	}

	if !resp.Success {
		if ferr := daemonFileError(fileOperationName(req.Operation), resp.Error); ferr != nil {
			return ferr
		}

		return errors.Errorf("file operation failed: %s", resp.Error)
	}

	return nil
}

// fileOperationName turns FILE_OPERATION_TYPE_DELETE into "delete" for FileError.Op.
func fileOperationName(op proto.FileOperationType) string {
	return strings.ToLower(strings.TrimPrefix(op.String(), "FILE_OPERATION_TYPE_"))
}

type chunkedCleanupReadCloser struct {
	io.ReadCloser

	transferID  string
	storage     files.StreamFileManager
	transferReg *transfers.Registry
	logger      *slog.Logger
}

func (c *chunkedCleanupReadCloser) Close() error {
	err := c.ReadCloser.Close()
	c.transferReg.Unregister(c.transferID)

	prefix := transfers.TransferPrefix(c.transferID)
	if cleanErr := c.storage.DeleteByPrefix(context.Background(), prefix); cleanErr != nil {
		c.logger.Warn("failed to cleanup transfer",
			"transfer_id", c.transferID, "error", cleanErr)
	}

	return err
}

type remoteCleanupReadCloser struct {
	io.ReadCloser

	transferID string
	storage    files.StreamFileManager
	logger     *slog.Logger
}

func (c *remoteCleanupReadCloser) Close() error {
	err := c.ReadCloser.Close()

	prefix := transfers.TransferPrefix(c.transferID)
	if cleanErr := c.storage.DeleteByPrefix(context.Background(), prefix); cleanErr != nil {
		c.logger.Warn("failed to cleanup remote transfer",
			"transfer_id", c.transferID, "error", cleanErr)
	}

	return err
}

func protoFileStatToFileInfo(f *proto.FileStat) *FileInfo {
	if f == nil {
		return nil
	}

	var modTime uint64
	if f.ModifiedAt != nil {
		ts := f.ModifiedAt.AsTime().Unix()
		if ts > 0 {
			modTime = uint64(ts)
		}
	}

	return &FileInfo{
		Name:          f.Name,
		Path:          f.Path,
		Size:          f.Size,
		TimeModified:  modTime,
		Type:          protoFileTypeToFileType(f.Type),
		Perm:          f.Mode,
		SymlinkTarget: f.SymlinkTarget,
	}
}

func protoFileTypeToFileType(t proto.FileType) FileType {
	switch t {
	case proto.FileType_FILE_TYPE_DIRECTORY:
		return FileTypeDir
	case proto.FileType_FILE_TYPE_REGULAR:
		return FileTypeFile
	case proto.FileType_FILE_TYPE_SYMLINK:
		return FileTypeSymlink
	case proto.FileType_FILE_TYPE_SOCKET:
		return FileTypeSocket
	case proto.FileType_FILE_TYPE_FIFO:
		return FileTypeNamedPipe
	case proto.FileType_FILE_TYPE_BLOCK_DEVICE:
		return FileTypeBlockDevice
	case proto.FileType_FILE_TYPE_CHAR_DEVICE:
		return FileTypeDevice
	default:
		return FileTypeUnknown
	}
}

func protoFileStatToDetails(s *proto.FileStat) *FileDetails {
	if s == nil {
		return &FileDetails{}
	}

	var modTime, accessTime uint64
	if s.ModifiedAt != nil {
		ts := s.ModifiedAt.AsTime().Unix()
		if ts > 0 {
			modTime = uint64(ts)
		}
	}
	if s.AccessedAt != nil {
		ts := s.AccessedAt.AsTime().Unix()
		if ts > 0 {
			accessTime = uint64(ts)
		}
	}

	return &FileDetails{
		Name:             s.Name,
		Size:             s.Size,
		ModificationTime: modTime,
		AccessTime:       accessTime,
		Perm:             s.Mode,
		Type:             protoFileTypeToFileType(s.Type),
		SymlinkTarget:    s.SymlinkTarget,
	}
}

func safeUint64ToInt64(v uint64) int64 {
	if v > uint64(math.MaxInt64) {
		return math.MaxInt64
	}

	return int64(v)
}

// stripWorkPath returns fullPath relative to workPath, defensively handling Windows
// separators and drive letters. Both inputs may use any mix of "/" and "\" as separators;
// the result is forward-slash relative. If a Windows volume name survives the prefix trim
// (e.g. workPath was empty or stored with a mismatched shape), it is stripped so the
// daemon cannot receive an absolute path and produce a doubled-join (C:\gameap\C:\gameap\...).
func stripWorkPath(workPath, fullPath string) string {
	normWork := strings.ReplaceAll(workPath, "\\", "/")
	normFull := strings.ReplaceAll(fullPath, "\\", "/")

	rel := strings.TrimPrefix(normFull, normWork)

	if len(rel) >= 2 && rel[1] == ':' && validation.IsASCIILetter(rel[0]) {
		rel = rel[2:]
	}

	rel = strings.TrimLeft(rel, "/")

	if rel == "" {
		return "."
	}

	return rel
}
