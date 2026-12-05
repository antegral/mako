package gui

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log"
	"os"
	"path/filepath"
	"slices"

	"github.com/ironpark/ggui"
	"github.com/ironpark/mako/internal/wire/protocol"
)

const (
	btwHistoryTurns = 48
	btwHistoryBytes = 256 << 10
)

type sideHistoryFile struct {
	path   string
	writer fileWriter
}

func (sq *sideQuestionState) loadHistory(info *protocol.SessionInfo) {
	if sq.history != nil || !isOMPACPSession(info) {
		return
	}
	key := sha256.Sum256([]byte(info.GetNodeId() + "\x00" + info.GetId()))
	path, err := configFile(filepath.Join("gui-btw", hex.EncodeToString(key[:])+".json"))
	if err != nil {
		log.Printf("mako: locate BTW history: %v", err)
		return
	}
	sq.history = &sideHistoryFile{path: path, writer: fileWriter{what: "BTW history"}}
	f, err := os.Open(path)
	if os.IsNotExist(err) {
		return
	}
	if err != nil {
		log.Printf("mako: read BTW history: %v", err)
		return
	}
	defer f.Close()
	var history []sideChatEntry
	// JSON can expand each byte of a question or answer into a six-byte escape.
	if err := json.NewDecoder(io.LimitReader(f, 2<<20)).Decode(&history); err != nil {
		log.Printf("mako: decode BTW history: %v", err)
		return
	}
	history = completedBTWHistory(history)
	for _, e := range history {
		sq.nextID = max(sq.nextID, e.ID)
	}
	sq.entries.Set(history)
}

func (sq *sideQuestionState) saveHistory() {
	if sq.history == nil {
		return
	}
	body, err := json.Marshal(completedBTWHistory(ggui.Peek(sq.entries)))
	if err != nil {
		log.Printf("mako: encode BTW history: %v", err)
		return
	}
	sq.history.writer.write(sq.history.path, body)
}

func completedBTWHistory(entries []sideChatEntry) []sideChatEntry {
	var history []sideChatEntry
	remaining := btwHistoryBytes
	for _, entry := range slices.Backward(entries) {
		if entry.Loading || entry.Err != "" || entry.Answer == "" {
			continue
		}
		size := len(entry.Question) + len(entry.Answer)
		if len(history) == btwHistoryTurns || size > remaining {
			break
		}
		remaining -= size
		history = append(history, entry)
	}
	slices.Reverse(history)
	return history
}
