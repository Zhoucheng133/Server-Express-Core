package main

import "C"

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"unicode/utf8"
)

func reply(data any, err error) *C.char {
	var result any
	if err != nil {
		result = map[string]any{"ok": false, "error": err.Error()}
	} else {
		result = map[string]any{"ok": true, "data": data}
	}
	b, marshalErr := json.Marshal(result)
	if marshalErr != nil {
		return returnString(`{"ok":false,"error":"serialization failed"}`)
	}
	return returnString(string(b))
}

func submitJSON(raw []byte) ([]string, error) {
	if !utf8.Valid(raw) {
		return nil, errors.New("expected UTF-8")
	}
	var req []transferRequest
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		return nil, err
	}
	if dec.Decode(new(any)) != io.EOF {
		return nil, errors.New("unexpected trailing JSON")
	}
	// Publish all tasks against the same connection before a reconnect can close it.
	globalSftpMutex.Lock()
	defer globalSftpMutex.Unlock()
	return tasks.submit(globalSftpConn, req)
}

//export SftpTransferStart
func SftpTransferStart(requests *C.char) *C.char {
	return reply(submitJSON([]byte(C.GoString(requests))))
}

//export SftpTransferList
func SftpTransferList() *C.char { return reply(tasks.list(), nil) }

//export SftpTransferGet
func SftpTransferGet(id *C.char) *C.char { return reply(tasks.action(C.GoString(id), "get")) }

//export SftpTransferCancel
func SftpTransferCancel(id *C.char) *C.char { return reply(tasks.action(C.GoString(id), "cancel")) }

//export SftpTransferForget
func SftpTransferForget(id *C.char) *C.char { return reply(tasks.action(C.GoString(id), "forget")) }
