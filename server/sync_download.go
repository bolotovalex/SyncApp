package main

import (
	"context"
	"encoding/hex"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"

	"lukechampine.com/blake3"
)

func (s *state) syncDownload(w http.ResponseWriter, r *http.Request) {
	resource, relative, ok := storageTarget(r)
	query, err := url.ParseQuery(r.URL.RawQuery)
	revision := query.Get("revision")
	if !ok || err != nil || len(query["revision"]) > 1 || len(query["block"]) > 1 {
		sendReply(w, reply{http.StatusBadRequest, nil}, nil)
		return
	}
	index := -1
	if query.Has("block") {
		index, err = strconv.Atoi(query.Get("block"))
		if revision == "" || err != nil || index < 0 {
			sendReply(w, reply{http.StatusBadRequest, nil}, nil)
			return
		}
	}
	item, file, status, err := s.authorizedRevision(r, resource, relative, revision)
	if status != http.StatusOK || err != nil {
		sendReply(w, reply{status, nil}, err)
		return
	}
	defer file.Close()
	if item.Size > 64<<30 {
		sendReply(w, reply{http.StatusRequestEntityTooLarge, nil}, nil)
		return
	}
	count := int((item.Size + downloadBlockSize - 1) / downloadBlockSize)
	if index >= count {
		sendReply(w, reply{http.StatusRequestedRangeNotSatisfiable, nil}, nil)
		return
	}
	select {
	case s.uploadBlockSlots <- struct{}{}:
		defer func() { <-s.uploadBlockSlots }()
	default:
		sendReply(w, reply{http.StatusTooManyRequests, nil}, nil)
		return
	}
	manifest, block, err := readDownload(r.Context(), file, item, count, index)
	if err != nil {
		sendReply(w, reply{}, err)
		return
	}
	w.Header().Set("ETag", strconv.Quote(item.Revision))
	if index < 0 {
		sendReply(w, reply{http.StatusOK, struct {
			Revision string           `json:"revision"`
			Manifest transferManifest `json:"manifest"`
		}{item.Revision, manifest}}, nil)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.Itoa(len(block)))
	_, _ = w.Write(block)
}

func readDownload(ctx context.Context, file *os.File, item indexedRevision, count, index int) (transferManifest, []byte, error) {
	manifest := transferManifest{Version: 1, Size: item.Size, Digest: item.Digest}
	stat, err := file.Stat()
	if err != nil {
		return manifest, nil, err
	}
	if !stat.Mode().IsRegular() || stat.Size() != item.Size {
		return manifest, nil, errSourceChanged
	}
	if index < 0 {
		manifest.Blocks = make([]transferBlock, 0, count)
	}
	whole := blake3.New(32, nil)
	buffer := make([]byte, downloadBlockSize)
	var result []byte
	reader := contextReader{ctx, file}
	for position := range count {
		length := int(min(int64(downloadBlockSize), item.Size-int64(position)*downloadBlockSize))
		chunk := buffer[:length]
		if _, err := io.ReadFull(reader, chunk); err != nil {
			return manifest, nil, err
		}
		_, _ = whole.Write(chunk)
		if index < 0 {
			manifest.Blocks = append(manifest.Blocks, transferBlock{Size: length, Digest: transferDigest(chunk)})
		} else if index == position {
			result = append([]byte(nil), chunk...)
		}
	}
	if n, err := reader.Read(buffer[:1]); n != 0 || err != io.EOF ||
		hex.EncodeToString(whole.Sum(nil)) != item.Digest {
		return manifest, nil, errSourceChanged
	}
	return manifest, result, nil
}
