package main

import (
	"bufio"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"hash/crc64"
	"io"
	"net/http"
	"strconv"
	"strings"
)

const (
	streamingUnsignedPayloadTrailer = "STREAMING-UNSIGNED-PAYLOAD-TRAILER"
	crc64NVMETrailer                = "x-amz-checksum-crc64nvme"
	maxAWSChunkLine                 = 8192
)

var crc64NVMETable = crc64.MakeTable(0x9a6c9329ac4bc9b5)

func updateCRC64NVME(crc uint64, data []byte) uint64 {
	crc = ^crc
	for _, value := range data {
		crc = crc64NVMETable[byte(crc)^value] ^ (crc >> 8)
	}
	return ^crc
}

func validateStreamingUnsignedRequest(r *http.Request, signedHeaders []string) (int64, error) {
	requiredHeaders := []string{
		"content-encoding",
		"x-amz-content-sha256",
		"x-amz-decoded-content-length",
		"x-amz-trailer",
	}
	for _, name := range requiredHeaders {
		if !containsString(signedHeaders, name) {
			return 0, errInvalidAuth
		}
	}
	if !strings.EqualFold(strings.TrimSpace(r.Header.Get("Content-Encoding")), "aws-chunked") {
		return 0, errNotImplemented
	}
	trailers := strings.Split(r.Header.Get("X-Amz-Trailer"), ",")
	if len(trailers) != 1 || !strings.EqualFold(strings.TrimSpace(trailers[0]), crc64NVMETrailer) {
		return 0, errNotImplemented
	}
	decodedLength, err := strconv.ParseInt(r.Header.Get("X-Amz-Decoded-Content-Length"), 10, 64)
	if err != nil || decodedLength < 0 {
		return 0, errInvalidAuth
	}
	return decodedLength, nil
}

type awsChunkedBody struct {
	body                io.ReadCloser
	reader              *bufio.Reader
	decodedLength       int64
	decodedBytes        int64
	chunkBytesLeft      uint64
	needChunkTerminator bool
	checksum            uint64
	done                bool
}

func newAWSChunkedBody(body io.ReadCloser, decodedLength int64) *awsChunkedBody {
	return &awsChunkedBody{
		body:          body,
		reader:        bufio.NewReaderSize(body, 4096),
		decodedLength: decodedLength,
	}
}

func (b *awsChunkedBody) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if b.done {
		return 0, io.EOF
	}
	for {
		if b.chunkBytesLeft > 0 {
			readSize := len(p)
			if uint64(readSize) > b.chunkBytesLeft {
				readSize = int(b.chunkBytesLeft)
			}
			n, err := b.reader.Read(p[:readSize])
			if n > 0 {
				b.checksum = updateCRC64NVME(b.checksum, p[:n])
				b.chunkBytesLeft -= uint64(n)
				b.decodedBytes += int64(n)
			}
			if err != nil {
				if errors.Is(err, io.EOF) {
					err = errInvalidAuth
				}
				return n, err
			}
			if n == 0 {
				return 0, io.ErrNoProgress
			}
			return n, nil
		}

		if b.needChunkTerminator {
			if err := b.consumeCRLF(); err != nil {
				return 0, err
			}
			b.needChunkTerminator = false
		}

		line, err := b.readLine()
		if err != nil {
			return 0, err
		}
		chunkSize, err := parseAWSChunkSize(line)
		if err != nil {
			return 0, err
		}
		if chunkSize == 0 {
			if b.decodedBytes != b.decodedLength {
				return 0, errInvalidAuth
			}
			if err := b.readChecksumTrailer(); err != nil {
				return 0, err
			}
			b.done = true
			return 0, io.EOF
		}
		if chunkSize > uint64(b.decodedLength-b.decodedBytes) {
			return 0, errInvalidAuth
		}
		b.chunkBytesLeft = chunkSize
		b.needChunkTerminator = true
	}
}

func (b *awsChunkedBody) Close() error {
	return b.body.Close()
}

func (b *awsChunkedBody) readLine() ([]byte, error) {
	line, err := b.reader.ReadSlice('\n')
	if err != nil || len(line) > maxAWSChunkLine || len(line) < 2 ||
		line[len(line)-2] != '\r' {
		return nil, errInvalidAuth
	}
	return line[:len(line)-2], nil
}

func parseAWSChunkSize(line []byte) (uint64, error) {
	if len(line) == 0 || len(line) > 16 {
		return 0, errInvalidAuth
	}
	for _, value := range line {
		if !(value >= '0' && value <= '9' || value >= 'a' && value <= 'f' ||
			value >= 'A' && value <= 'F') {
			return 0, errInvalidAuth
		}
	}
	size, err := strconv.ParseUint(string(line), 16, 64)
	if err != nil {
		return 0, errInvalidAuth
	}
	return size, nil
}

func (b *awsChunkedBody) consumeCRLF() error {
	var terminator [2]byte
	if _, err := io.ReadFull(b.reader, terminator[:]); err != nil ||
		terminator != [2]byte{'\r', '\n'} {
		return errInvalidAuth
	}
	return nil
}

func (b *awsChunkedBody) readChecksumTrailer() error {
	if next, err := b.reader.Peek(2); err == nil && next[0] == '\r' && next[1] == '\n' {
		if _, err := b.reader.Discard(2); err != nil {
			return errInvalidAuth
		}
	}
	line, err := b.readLine()
	if err != nil {
		return err
	}
	name, value, found := strings.Cut(string(line), ":")
	if !found || !strings.EqualFold(strings.TrimSpace(name), crc64NVMETrailer) {
		return errInvalidAuth
	}
	checksumBytes, err := base64.StdEncoding.DecodeString(strings.TrimSpace(value))
	if err != nil || len(checksumBytes) != 8 {
		return errBadDigest
	}
	emptyLine, err := b.readLine()
	if err != nil || len(emptyLine) != 0 {
		return errInvalidAuth
	}
	if binary.BigEndian.Uint64(checksumBytes) != b.checksum {
		return errBadDigest
	}
	if _, err := b.reader.ReadByte(); err != io.EOF {
		return errInvalidAuth
	}
	return nil
}
