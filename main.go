package main

/*
#include <stdlib.h>
*/
import "C"

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

type SftpConnection struct {
	client  *ssh.Client
	sftpCli *sftp.Client
}

type TransferProgress struct {
	Active                bool   `json:"active"`
	TotalBytes            uint64 `json:"total_bytes"`
	TransferredBytes      uint64 `json:"transferred_bytes"`
	CurrentFile           string `json:"current_file"`
	CurrentFileBytes      uint64 `json:"current_file_bytes"`
	CurrentFileTotalBytes uint64 `json:"current_file_total_bytes"`
}

type FileInfo struct {
	ModifiedMS int64   `json:"modified_ms"`
	FileType   string  `json:"type"`
	Name       string  `json:"name"`
	Size       *uint64 `json:"size,omitempty"`
}

var (
	globalSftpMutex sync.Mutex
	globalSftpConn  *SftpConnection

	outgoing, incoming transferChannel
)

type transferChannel struct {
	legacyLock       sync.Mutex
	progressMutex    sync.Mutex
	transferProgress TransferProgress
	cancelFlag       atomic.Bool
}

func returnString(s string) *C.char {
	return C.CString(s)
}

func returnOk() *C.char {
	return returnString("OK")
}

func returnErr(format string, args ...interface{}) *C.char {
	msg := fmt.Sprintf(format, args...)
	return returnString("ERR: " + msg)
}

func (ch *transferChannel) startTransfer(totalBytes uint64) {
	ch.progressMutex.Lock()
	defer ch.progressMutex.Unlock()
	ch.transferProgress = TransferProgress{
		Active:     true,
		TotalBytes: totalBytes,
	}
}

func (ch *transferChannel) finishTransfer() {
	ch.progressMutex.Lock()
	defer ch.progressMutex.Unlock()
	ch.transferProgress.Active = false
}

func (ch *transferChannel) startFile(path string, totalBytes uint64) {
	ch.progressMutex.Lock()
	defer ch.progressMutex.Unlock()
	ch.transferProgress.CurrentFile = path
	ch.transferProgress.CurrentFileTotalBytes = totalBytes
	ch.transferProgress.CurrentFileBytes = 0
}

func (ch *transferChannel) addTransferred(bytes uint64) {
	ch.progressMutex.Lock()
	defer ch.progressMutex.Unlock()
	ch.transferProgress.TransferredBytes += bytes
	ch.transferProgress.CurrentFileBytes += bytes
}

func (ch *transferChannel) isCancelled() bool {
	return ch.cancelFlag.Load()
}

func (ch *transferChannel) resetCancel() {
	ch.cancelFlag.Store(false)
}

//export SftpCancel
func SftpCancel() *C.char {
	outgoing.cancelFlag.Store(true)
	return returnOk()
}

//export SftpCancelDownload
func SftpCancelDownload() *C.char {
	incoming.cancelFlag.Store(true)
	return returnOk()
}

//export SftpTransferProgress
func SftpTransferProgress() *C.char { return outgoing.progressJSON() }

//export SftpDownloadProgress
func SftpDownloadProgress() *C.char { return incoming.progressJSON() }

func (ch *transferChannel) progressJSON() *C.char {
	ch.progressMutex.Lock()
	p := ch.transferProgress
	ch.progressMutex.Unlock()
	data, err := json.Marshal(p)
	if err != nil {
		return returnErr("Progress serialization failed: %v", err)
	}
	return returnString(string(data))
}

//export SSHLogin
func SSHLogin(url, port, username, password *C.char) *C.char {
	addr := net.JoinHostPort(C.GoString(url), C.GoString(port))
	user := C.GoString(username)
	pass := C.GoString(password)

	config := &ssh.ClientConfig{
		User: user,
		Auth: []ssh.AuthMethod{
			ssh.Password(pass),
		},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		Timeout:         15 * time.Second,
	}

	conn, err := net.DialTimeout("tcp", addr, 15*time.Second)
	if err != nil {
		return returnErr("TCP connection failed: %v", err)
	}

	c, chans, reqs, err := ssh.NewClientConn(conn, addr, config)
	if err != nil {
		conn.Close()
		return returnErr("Handshake/Authentication failed: %v", err)
	}
	client := ssh.NewClient(c, chans, reqs)

	sftpCli, err := sftp.NewClient(client)
	if err != nil {
		client.Close()
		return returnErr("SFTP initialization failed: %v", err)
	}

	globalSftpMutex.Lock()
	defer globalSftpMutex.Unlock()
	if globalSftpConn != nil {
		globalSftpConn.close()
	}
	globalSftpConn = &SftpConnection{
		client:  client,
		sftpCli: sftpCli,
	}

	return returnOk()
}

//export SftpList
func SftpList(path *C.char) *C.char {
	pStr := normalizePath(C.GoString(path))

	globalSftpMutex.Lock()
	conn := globalSftpConn
	globalSftpMutex.Unlock()

	if conn == nil || conn.sftpCli == nil {
		return returnErr("Not connected")
	}

	entries, err := conn.sftpCli.ReadDir(pStr)
	if err != nil {
		return returnErr("List failed: %v", err)
	}

	fileInfos := make([]FileInfo, 0)
	for _, entry := range entries {
		name := entry.Name()
		if name == "." || name == ".." {
			continue
		}
		fType := "file"
		var size *uint64 = nil
		if entry.IsDir() {
			fType = "dir"
		} else {
			s := uint64(entry.Size())
			size = &s
		}
		fileInfos = append(fileInfos, FileInfo{
			FileType:   fType,
			ModifiedMS: entry.ModTime().UnixMilli(),
			Name:       name,
			Size:       size,
		})
	}

	data, err := json.Marshal(fileInfos)
	if err != nil {
		return returnErr("JSON serialization failed: %v", err)
	}
	return returnString(string(data))
}

//export SftpDownload
func SftpDownload(remote, local *C.char) *C.char {
	src := normalizePath(C.GoString(remote))
	name := filepath.Base(src)
	if !filepath.IsLocal(name) || name == "." {
		return returnErr("Invalid remote path")
	}
	return legacyTransfer(&incoming, transferRequest{"download", filepath.Join(C.GoString(local), name), src})
}

func legacyTransfer(ch *transferChannel, r transferRequest) *C.char {
	if !ch.legacyLock.TryLock() {
		return returnErr("Legacy transfer busy")
	}
	defer ch.legacyLock.Unlock()
	ch.resetCancel()
	globalSftpMutex.Lock()
	conn := globalSftpConn
	globalSftpMutex.Unlock()
	if conn == nil || conn.sftpCli == nil {
		return returnErr("Not connected")
	}
	engine := transferEngine{conn.sftpCli, ch, true}
	defer ch.finishTransfer()
	if err := engine.run(r); err != nil && err != errCancelled {
		return returnErr("%v", err)
	}
	return returnOk()
}

func normalizePath(p string) string {
	p = strings.ReplaceAll(p, "\\", "/")
	cleaned := filepath.Clean(p)
	return filepath.ToSlash(cleaned)
}

func ensureRemoteDir(sftpCli *sftp.Client, remoteDir string) error {
	remoteDir = normalizePath(remoteDir)
	parts := strings.Split(remoteDir, "/")
	cur := ""
	for _, part := range parts {
		if part == "" {
			continue
		}
		cur += "/" + part
		_ = sftpCli.Mkdir(cur)
	}
	return nil
}

//export SftpUpload
func SftpUpload(remote, local *C.char) *C.char {
	return legacyTransfer(&outgoing, transferRequest{"upload", C.GoString(local), normalizePath(C.GoString(remote))})
}

func sftpRmRf(sftpCli *sftp.Client, path string) error {
	info, err := sftpCli.Stat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return sftpCli.Remove(path)
	}

	entries, err := sftpCli.ReadDir(path)
	if err != nil {
		return err
	}

	for _, entry := range entries {
		name := entry.Name()
		if name == "." || name == ".." {
			continue
		}
		childPath := filepath.ToSlash(filepath.Join(path, name))
		if err := sftpRmRf(sftpCli, childPath); err != nil {
			return err
		}
	}
	return sftpCli.RemoveDirectory(path)
}

//export SftpDelete
func SftpDelete(path *C.char) *C.char {
	pathStr := normalizePath(C.GoString(path))

	globalSftpMutex.Lock()
	conn := globalSftpConn
	globalSftpMutex.Unlock()

	if conn == nil || conn.sftpCli == nil {
		return returnErr("Not connected")
	}

	if err := sftpRmRf(conn.sftpCli, pathStr); err != nil {
		return returnErr("Delete failed: %v", err)
	}
	return returnOk()
}

//export SftpRename
func SftpRename(path, newName *C.char) *C.char {
	oldP := normalizePath(C.GoString(path))
	newP := C.GoString(newName)

	if strings.Contains(newP, "/") || strings.Contains(newP, "\\") {
		return returnErr("Invalid new name: cannot contain '/' or '\\'")
	}

	parent := filepath.ToSlash(filepath.Dir(oldP))
	var newPath string
	if parent == "" || parent == "." {
		newPath = newP
	} else {
		newPath = parent + "/" + newP
	}

	globalSftpMutex.Lock()
	conn := globalSftpConn
	globalSftpMutex.Unlock()

	if conn == nil || conn.sftpCli == nil {
		return returnErr("Not connected")
	}

	if err := conn.sftpCli.Rename(oldP, newPath); err != nil {
		return returnErr("Rename failed: %v", err)
	}
	return returnOk()
}

//export SftpMkdir
func SftpMkdir(path, name *C.char) *C.char {
	pStr := normalizePath(C.GoString(path))
	nStr := C.GoString(name)

	var fullPath string
	if strings.HasSuffix(pStr, "/") {
		fullPath = pStr + nStr
	} else {
		fullPath = pStr + "/" + nStr
	}
	fullPath = normalizePath(fullPath)

	globalSftpMutex.Lock()
	conn := globalSftpConn
	globalSftpMutex.Unlock()

	if conn == nil || conn.sftpCli == nil {
		return returnErr("Not connected")
	}

	if err := conn.sftpCli.Mkdir(fullPath); err != nil {
		return returnErr("Mkdir failed: %v", err)
	}
	return returnOk()
}

func sftpGetTotalSize(sftpCli *sftp.Client, path string) (uint64, error) {
	info, err := sftpCli.Stat(path)
	if err != nil {
		return 0, err
	}
	if info.IsDir() {
		entries, err := sftpCli.ReadDir(path)
		if err != nil {
			return 0, err
		}
		var total uint64 = 0
		for _, entry := range entries {
			name := entry.Name()
			if name == "." || name == ".." {
				continue
			}
			childPath := filepath.ToSlash(filepath.Join(path, name))
			sz, err := sftpGetTotalSize(sftpCli, childPath)
			if err != nil {
				return 0, err
			}
			total += sz
		}
		return total, nil
	}
	return uint64(info.Size()), nil
}

func sftpCopyRecursive(sftpCli *sftp.Client, src, dest string) error {
	if outgoing.isCancelled() {
		return fmt.Errorf("Cancelled")
	}

	info, err := sftpCli.Stat(src)
	if err != nil {
		return err
	}

	if info.IsDir() {
		_ = sftpCli.Mkdir(dest)
		entries, err := sftpCli.ReadDir(src)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if outgoing.isCancelled() {
				return fmt.Errorf("Cancelled")
			}
			name := entry.Name()
			if name == "." || name == ".." {
				continue
			}
			childSrc := filepath.ToSlash(filepath.Join(src, name))
			childDest := filepath.ToSlash(filepath.Join(dest, name))
			if err := sftpCopyRecursive(sftpCli, childSrc, childDest); err != nil {
				return err
			}
		}
	} else {
		if parent := filepath.ToSlash(filepath.Dir(dest)); parent != "" && parent != "." {
			_ = ensureRemoteDir(sftpCli, parent)
		}

		fileSize := uint64(info.Size())
		outgoing.startFile(src, fileSize)

		srcFile, err := sftpCli.Open(src)
		if err != nil {
			return err
		}
		defer srcFile.Close()

		destFile, err := sftpCli.Create(dest)
		if err != nil {
			return err
		}
		defer destFile.Close()

		buf := make([]byte, 512*1024)
		for {
			if outgoing.isCancelled() {
				return fmt.Errorf("Cancelled")
			}
			n, err := srcFile.Read(buf)
			if n > 0 {
				if _, werr := destFile.Write(buf[:n]); werr != nil {
					return werr
				}
				outgoing.addTransferred(uint64(n))
			}
			if err != nil {
				if err == io.EOF {
					break
				}
				return err
			}
		}
	}
	return nil
}

//export SftpCopy
func SftpCopy(path, dest, filesJson *C.char) *C.char {
	pathStr := normalizePath(C.GoString(path))
	destStr := normalizePath(C.GoString(dest))
	filesJsonStr := C.GoString(filesJson)

	var files []string
	if err := json.Unmarshal([]byte(filesJsonStr), &files); err != nil {
		return returnErr("Invalid files json: %v", err)
	}

	if !outgoing.legacyLock.TryLock() {
		return returnErr("Legacy transfer busy")
	}
	defer outgoing.legacyLock.Unlock()
	outgoing.resetCancel()

	globalSftpMutex.Lock()
	conn := globalSftpConn
	globalSftpMutex.Unlock()

	if conn == nil || conn.sftpCli == nil {
		return returnErr("Not connected")
	}

	pathP := filepath.ToSlash(pathStr)
	destP := filepath.ToSlash(destStr)

	var totalBytes uint64 = 0
	for _, file := range files {
		filePath := filepath.ToSlash(filepath.Join(pathP, file))
		sz, err := sftpGetTotalSize(conn.sftpCli, filePath)
		if err != nil {
			return returnErr("File not found in path: %s", file)
		}
		totalBytes += sz
	}

	outgoing.startTransfer(totalBytes)

	var copyErr error = nil
	for _, file := range files {
		if outgoing.isCancelled() {
			copyErr = fmt.Errorf("Cancelled")
			break
		}
		srcPath := filepath.ToSlash(filepath.Join(pathP, file))
		destPath := filepath.ToSlash(filepath.Join(destP, file))
		if err := sftpCopyRecursive(conn.sftpCli, srcPath, destPath); err != nil {
			copyErr = fmt.Errorf("Copy failed for %s: %v", file, err)
			break
		}
	}

	outgoing.finishTransfer()

	if copyErr != nil {
		if copyErr.Error() == "Cancelled" {
			return returnErr("Cancelled")
		}
		return returnErr("%v", copyErr)
	}

	if outgoing.isCancelled() {
		return returnErr("Cancelled")
	}
	return returnOk()
}

//export SftpMove
func SftpMove(path, dest, filesJson *C.char) *C.char {
	pathStr := normalizePath(C.GoString(path))
	destStr := normalizePath(C.GoString(dest))
	filesJsonStr := C.GoString(filesJson)

	var files []string
	if err := json.Unmarshal([]byte(filesJsonStr), &files); err != nil {
		return returnErr("Invalid files json: %v", err)
	}

	if !outgoing.legacyLock.TryLock() {
		return returnErr("Legacy transfer busy")
	}
	defer outgoing.legacyLock.Unlock()
	outgoing.resetCancel()

	globalSftpMutex.Lock()
	conn := globalSftpConn
	globalSftpMutex.Unlock()

	if conn == nil || conn.sftpCli == nil {
		return returnErr("Not connected")
	}

	pathP := filepath.ToSlash(pathStr)
	destP := filepath.ToSlash(destStr)

	var totalBytes uint64 = 0
	for _, file := range files {
		filePath := filepath.ToSlash(filepath.Join(pathP, file))
		sz, err := sftpGetTotalSize(conn.sftpCli, filePath)
		if err != nil {
			return returnErr("File not found in path: %s", file)
		}
		totalBytes += sz
	}

	outgoing.startTransfer(totalBytes)

	var moveErr error = nil
	for _, file := range files {
		if outgoing.isCancelled() {
			moveErr = fmt.Errorf("Cancelled")
			break
		}
		srcPath := filepath.ToSlash(filepath.Join(pathP, file))
		destPath := filepath.ToSlash(filepath.Join(destP, file))

		if err := conn.sftpCli.Rename(srcPath, destPath); err != nil {
			// Fallback to copy then remove
			if err := sftpCopyRecursive(conn.sftpCli, srcPath, destPath); err != nil {
				moveErr = fmt.Errorf("Move (copy part) failed for %s: %v", file, err)
				break
			}
			if err := sftpRmRf(conn.sftpCli, srcPath); err != nil {
				moveErr = fmt.Errorf("Move (remove old part) failed for %s: %v", file, err)
				break
			}
		} else {
			if sz, err := sftpGetTotalSize(conn.sftpCli, destPath); err == nil {
				outgoing.addTransferred(sz)
			}
		}
	}

	outgoing.finishTransfer()

	if moveErr != nil {
		if moveErr.Error() == "Cancelled" {
			return returnErr("Cancelled")
		}
		return returnErr("%v", moveErr)
	}

	if outgoing.isCancelled() {
		return returnErr("Cancelled")
	}
	return returnOk()
}

func (conn *SftpConnection) close() {
	tasks.cancelConnection(conn)
	// Closing the transport first releases pending SFTP calls.
	if conn.client != nil {
		conn.client.Close()
	}
	if conn.sftpCli != nil {
		conn.sftpCli.Close()
	}
}

//export Disconnect
func Disconnect() *C.char {
	globalSftpMutex.Lock()
	defer globalSftpMutex.Unlock()

	if globalSftpConn != nil {
		globalSftpConn.close()
		globalSftpConn = nil
	}
	return returnOk()
}

//export FreeString
func FreeString(ptr *C.char) {
	if ptr != nil {
		C.free(unsafe.Pointer(ptr))
	}
}

func main() {}
