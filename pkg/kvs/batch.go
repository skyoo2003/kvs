package kvs

import (
	"bufio"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"io"
)

// A log is a run of batches: a header, then the records of whole transactions, one to a line. A batch is
// what one flush put on disk, and the next is only written once that flush is done. So a batch that does
// not check out was never acknowledged if it is the last, and was if anything follows it.
//
// An empty batch is the seal. Every rewrite ends with one before it takes the place of the log, so what
// comes before it is known to have been complete.
//
// The header is batchMark, the length of the records, their CRC-32C, and the CRC-32C of the header up to
// there, with the numbers in big-endian order.

// batchMark starts every header. Its first byte is in no UTF-8 text, and records are JSON, so none holds
// one. Logs before format 4 have no headers and start with the brace of a record.
const batchMark = "\xffkvs"

const (
	batchLengthAt   = len(batchMark)
	batchSumAt      = batchLengthAt + 8
	batchHeadSumAt  = batchSumAt + 4
	batchHeaderSize = batchHeadSumAt + 4
)

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

func batchHeader(records []byte) []byte {
	header := make([]byte, 0, batchHeaderSize)
	header = append(header, batchMark...)
	header = binary.BigEndian.AppendUint64(header, uint64(len(records)))
	header = binary.BigEndian.AppendUint32(header, crc32.Checksum(records, castagnoli))

	return binary.BigEndian.AppendUint32(header, crc32.Checksum(header, castagnoli))
}

// parseBatchHeader returns what a header says about its records, and whether it is one at all.
func parseBatchHeader(header []byte) (length uint64, sum uint32, ok bool) {
	if len(header) != batchHeaderSize || string(header[:batchLengthAt]) != batchMark ||
		binary.BigEndian.Uint32(header[batchHeadSumAt:]) != crc32.Checksum(header[:batchHeadSumAt], castagnoli) {
		return 0, 0, false
	}

	return binary.BigEndian.Uint64(header[batchLengthAt:]), binary.BigEndian.Uint32(header[batchSumAt:]), true
}

func writeBatch(w io.Writer, records []byte) error {
	if _, err := w.Write(batchHeader(records)); err != nil {
		return err
	}
	_, err := w.Write(records)

	return err
}

// peekBatchHeader is parseBatchHeader for what r is about to read. Fewer bytes than a header are not one.
func peekBatchHeader(r *bufio.Reader) (length uint64, sum uint32, ok bool, err error) {
	header, err := r.Peek(batchHeaderSize)
	if err != nil && !errors.Is(err, io.EOF) {
		return 0, 0, false, err
	}
	length, sum, ok = parseBatchHeader(header)

	return length, sum, ok, nil
}

// batchFollows reports whether a header starts anywhere after the next byte of r.
func batchFollows(r *bufio.Reader) (bool, error) {
	for {
		_, err := r.Discard(1)
		for err == nil || errors.Is(err, bufio.ErrBufferFull) {
			if _, err = r.ReadSlice(batchMark[0]); err == nil {
				break
			}
		}
		if errors.Is(err, io.EOF) {
			return false, nil
		}
		if err == nil {
			err = r.UnreadByte()
		}
		if err != nil {
			return false, err
		}

		if _, _, ok, err := peekBatchHeader(r); ok || err != nil {
			return ok, err
		}
	}
}
