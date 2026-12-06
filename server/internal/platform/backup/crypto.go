package backup

// Backup encryption. Each backup has its own random data key, sealed with
// the app key (associated data "backup:" + the backup id) and stored in the plaintext manifest. Every file of the
// snapshot is the STREAM construction of ChaCha20-Poly1305 (aead::stream, big-endian 32-bit counter):
// a random 7-byte nonce prefix, then 64 KiB chunks with a 16-byte tag each; the last chunk (0 to 64 KiB) is
// marked as last, so a truncated file does not decrypt. A chunk's nonce is prefix || counter (4 bytes, big
// endian) || last flag (1 byte). Each chunk's associated data is the file's path in the snapshot, so files cannot
// be swapped.

import (
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"io"
	"os"

	"golang.org/x/crypto/chacha20poly1305"
)

const (
	encryptionAlgorithm = "chacha20poly1305-stream"
	chunkSize           = 64 * 1024
	tagSize             = 16
	noncePrefixSize     = 7
	sealNonceSize       = 12
	readBufferSize      = 1024 * 1024
)

// dataKey is the random key of one backup.
type dataKey [32]byte

func (dataKey) String() string { return "DataKey(<redacted>)" }

func generateDataKey() (dataKey, error) {
	var key dataKey
	_, err := rand.Read(key[:])
	return key, err
}

func keyAAD(backupID string) []byte { return []byte("backup:" + backupID) }

// seal is base64 of nonce(12) || ciphertext of the key under the app key.
func (k dataKey) seal(appKey *[32]byte, backupID string) (string, error) {
	aead, err := chacha20poly1305.New(appKey[:])
	if err != nil {
		return "", cryptoError(manifestFile)
	}
	nonce := make([]byte, sealNonceSize, sealNonceSize+len(k)+tagSize)
	if _, err := rand.Read(nonce); err != nil {
		return "", cryptoError(manifestFile)
	}
	return base64.StdEncoding.EncodeToString(aead.Seal(nonce, nonce, k[:], keyAAD(backupID))), nil
}

// openDataKey is false when sealed was not sealed with appKey for backupID.
func openDataKey(sealed string, appKey *[32]byte, backupID string) (dataKey, bool) {
	raw, err := base64.StdEncoding.DecodeString(sealed)
	if err != nil || len(raw) < sealNonceSize {
		return dataKey{}, false
	}
	aead, err := chacha20poly1305.New(appKey[:])
	if err != nil {
		return dataKey{}, false
	}
	key, err := aead.Open(nil, raw[:sealNonceSize], raw[sealNonceSize:], keyAAD(backupID))
	if err != nil || len(key) != 32 {
		return dataKey{}, false
	}
	return dataKey(key), true
}

// stream is the STREAM state of one file: its cipher, nonce prefix and next chunk counter.
type stream struct {
	aead    cipher.AEAD
	prefix  [noncePrefixSize]byte
	counter uint32
	path    string
}

func (s *stream) nonce(last bool) []byte {
	nonce := make([]byte, sealNonceSize)
	copy(nonce, s.prefix[:])
	binary.BigEndian.PutUint32(nonce[noncePrefixSize:], s.counter)
	if last {
		nonce[sealNonceSize-1] = 1
	}
	return nonce
}

// next seals or opens one chunk. The counter must not wrap (aead::stream fails at u32::MAX).
func (s *stream) next(data []byte, last, encrypt bool, output []byte) ([]byte, error) {
	if s.counter == ^uint32(0) {
		return nil, cryptoError(s.path)
	}
	nonce := s.nonce(last)
	s.counter++
	if encrypt {
		return s.aead.Seal(output, nonce, data, []byte(s.path)), nil
	}
	opened, err := s.aead.Open(output, nonce, data, []byte(s.path))
	if err != nil {
		return nil, cryptoError(s.path)
	}
	return opened, nil
}

// sealer encrypts a file pushed in pieces of any size. A full chunk is sealed only once more data arrives, so
// finish can mark the last one.
type sealer struct {
	stream     stream
	headerSent bool
	buffer     []byte
}

// sealer encrypts the file stored at path (relative to the snapshot, /-separated).
func (k dataKey) sealer(path string) (*sealer, error) {
	aead, err := chacha20poly1305.New(k[:])
	if err != nil {
		return nil, err
	}
	s := &sealer{stream: stream{aead: aead, path: path}, buffer: make([]byte, 0, chunkSize)}
	if _, err := rand.Read(s.stream.prefix[:]); err != nil {
		return nil, err
	}
	return s, nil
}

// update appends the ciphertext that data completes to output.
func (s *sealer) update(data, output []byte) ([]byte, error) {
	if !s.headerSent {
		output = append(output, s.stream.prefix[:]...)
		s.headerSent = true
	}
	for len(data) > 0 {
		if len(s.buffer) == chunkSize {
			var err error
			if output, err = s.stream.next(s.buffer, false, true, output); err != nil {
				return nil, err
			}
			s.buffer = s.buffer[:0]
		}
		take := min(chunkSize-len(s.buffer), len(data))
		s.buffer = append(s.buffer, data[:take]...)
		data = data[take:]
	}
	return output, nil
}

func (s *sealer) finish(output []byte) ([]byte, error) {
	if !s.headerSent {
		output = append(output, s.stream.prefix[:]...)
		s.headerSent = true
	}
	return s.stream.next(s.buffer, true, true, output)
}

// opener decrypts a file pushed in pieces of any size; the mirror of sealer.
type opener struct {
	key    dataKey
	prefix []byte
	stream *stream
	buffer []byte
	path   string
}

func (k dataKey) opener(path string) *opener {
	return &opener{key: k, prefix: make([]byte, 0, noncePrefixSize), buffer: make([]byte, 0, chunkSize+tagSize), path: path}
}

// update appends the plaintext that data completes to output.
func (o *opener) update(data, output []byte) ([]byte, error) {
	if o.stream == nil {
		take := min(noncePrefixSize-len(o.prefix), len(data))
		o.prefix = append(o.prefix, data[:take]...)
		data = data[take:]
		if len(o.prefix) < noncePrefixSize {
			return output, nil
		}
		aead, err := chacha20poly1305.New(o.key[:])
		if err != nil {
			return nil, err
		}
		o.stream = &stream{aead: aead, path: o.path}
		copy(o.stream.prefix[:], o.prefix)
	}
	for len(data) > 0 {
		if len(o.buffer) == chunkSize+tagSize {
			var err error
			if output, err = o.stream.next(o.buffer, false, false, output); err != nil {
				return nil, err
			}
			o.buffer = o.buffer[:0]
		}
		take := min(chunkSize+tagSize-len(o.buffer), len(data))
		o.buffer = append(o.buffer, data[:take]...)
		data = data[take:]
	}
	return output, nil
}

func (o *opener) finish(output []byte) ([]byte, error) {
	if o.stream == nil {
		return nil, cryptoError(o.path)
	}
	return o.stream.next(o.buffer, true, false, output)
}

// sealBytes and openBytes are a whole small file at once (tables.json).
func (k dataKey) sealBytes(path string, data []byte) ([]byte, error) {
	s, err := k.sealer(path)
	if err != nil {
		return nil, err
	}
	out, err := s.update(data, nil)
	if err != nil {
		return nil, err
	}
	return s.finish(out)
}

func (k dataKey) openBytes(path string, data []byte) ([]byte, error) {
	o := k.opener(path)
	out, err := o.update(data, nil)
	if err != nil {
		return nil, err
	}
	return o.finish(out)
}

// encryptFile writes source encrypted as the snapshot file path to destination.
func encryptFile(source, destination string, key dataKey, path string, cancelled func() error) error {
	input, err := os.Open(source)
	if err != nil {
		return ioError(source, err)
	}
	defer input.Close()
	output, err := os.Create(destination)
	if err != nil {
		return ioError(destination, err)
	}
	defer output.Close()
	s, err := key.sealer(path)
	if err != nil {
		return cryptoError(path)
	}
	buffer := make([]byte, readBufferSize)
	sealed := make([]byte, 0, readBufferSize+readBufferSize/chunkSize*tagSize+chunkSize)
	for {
		if err := cancelled(); err != nil {
			return err
		}
		n, err := input.Read(buffer)
		if n > 0 {
			if sealed, err = s.update(buffer[:n], sealed[:0]); err != nil {
				return err
			}
			if _, err := output.Write(sealed); err != nil {
				return ioError(destination, err)
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return ioError(source, err)
		}
	}
	if sealed, err = s.finish(sealed[:0]); err != nil {
		return err
	}
	if _, err := output.Write(sealed); err != nil {
		return ioError(destination, err)
	}
	if err := output.Sync(); err != nil {
		return ioError(destination, err)
	}
	return nil
}

// decryptFile writes the snapshot file source (stored as path) decrypted to the new file destination.
func decryptFile(source, destination string, key dataKey, path string) error {
	input, err := os.Open(source)
	if err != nil {
		return ioError(source, err)
	}
	defer input.Close()
	output, err := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return ioError(destination, err)
	}
	defer output.Close()
	o := key.opener(path)
	if _, err := io.Copy(output, &decryptingReader{source: input, opener: o, sourcePath: source}); err != nil {
		var backupError *Error
		if errors.As(err, &backupError) {
			return err
		}
		return ioError(destination, err)
	}
	if err := output.Sync(); err != nil {
		return ioError(destination, err)
	}
	return nil
}

// decryptingReader is the plaintext of an encrypted snapshot file, decrypted as it is read: a file is never held
// in memory.
type decryptingReader struct {
	source     io.Reader
	sourcePath string
	opener     *opener
	buffer     []byte
	pending    []byte
	done       bool
}

func (r *decryptingReader) Read(p []byte) (int, error) {
	if r.buffer == nil {
		r.buffer = make([]byte, 256*1024)
	}
	for len(r.pending) == 0 {
		if r.done {
			return 0, io.EOF
		}
		n, err := r.source.Read(r.buffer)
		if n > 0 {
			opened, openErr := r.opener.update(r.buffer[:n], r.pending[:0])
			if openErr != nil {
				return 0, openErr
			}
			r.pending = opened
		}
		if err == io.EOF {
			opened, openErr := r.opener.finish(r.pending)
			if openErr != nil {
				return 0, openErr
			}
			r.pending = opened
			r.done = true
		} else if err != nil {
			return 0, ioError(r.sourcePath, err)
		}
	}
	n := copy(p, r.pending)
	r.pending = r.pending[n:]
	return n, nil
}
