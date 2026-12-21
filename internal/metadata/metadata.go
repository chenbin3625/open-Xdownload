package metadata

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"hash"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/chenbin3625/open-Xdownload/internal/parser"
)

// Sidecar 是写入到媒体文件同目录的 JSON 元数据快照，兼容常见媒体库整理工具。
type Sidecar struct {
	Version        int                  `json:"version"`
	TweetID        string               `json:"tweetId"`
	TweetURL       string               `json:"tweetUrl"`
	AuthorID       string               `json:"authorId,omitempty"`
	AuthorName     string               `json:"authorName,omitempty"`
	AuthorHandle   string               `json:"authorScreenName,omitempty"`
	PublishedAt    time.Time            `json:"publishedAt"`
	Text           string               `json:"text"`
	MediaID        string               `json:"mediaId,omitempty"`
	MediaType      parser.MediaType     `json:"mediaType,omitempty"`
	MediaURL       string               `json:"mediaUrl,omitempty"`
	AltText        string               `json:"altText,omitempty"`
	ConversationID string               `json:"conversationId,omitempty"`
	Metrics        *parser.TweetMetrics `json:"metrics,omitempty"`
	ArchivedAt     time.Time            `json:"archivedAt"`
}

// WriteSidecarAndEmbed 将推文与媒体元数据写入伴随 .json 文件，并在支持的图片格式
// （JPEG / PNG）中无损嵌入标准 XMP 元数据（作者、正文、原链接、发布时间）。
// 任何格式不支持嵌入时静默跳过嵌入，但保留 JSON 伴随文件，确保不影响主下载流程。
func WriteSidecarAndEmbed(filePath string, tweet parser.TweetData, media parser.Media) error {
	_, _, _, err := WriteSidecarAndEmbedWithHash(filePath, tweet, media)
	return err
}

// WriteSidecarAndEmbedWithHash 与 WriteSidecarAndEmbed 相同，但在嵌入修改图片时
// 单遍流式计算更新后的 SHA-256 哈希与字节数，避免调用方二次读取整文件。
func WriteSidecarAndEmbedWithHash(filePath string, tweet parser.TweetData, media parser.Media) (hashHex string, size int64, modified bool, err error) {
	if strings.TrimSpace(filePath) == "" {
		return "", 0, false, nil
	}
	sidecar := Sidecar{
		Version:        1,
		TweetID:        tweet.ID,
		TweetURL:       tweet.URL,
		AuthorID:       tweet.Author.ID,
		AuthorName:     tweet.Author.Name,
		AuthorHandle:   tweet.Author.ScreenName,
		PublishedAt:    tweet.CreatedAt.UTC(),
		Text:           tweet.Text,
		MediaID:        media.ID,
		MediaType:      media.Type,
		MediaURL:       parser.MediaDownloadURL(media),
		AltText:        media.AltText,
		ConversationID: tweet.ConversationID,
		Metrics:        tweet.Metrics,
		ArchivedAt:     time.Now().UTC(),
	}
	if err := writeSidecarJSON(filePath+".json", sidecar); err != nil {
		return "", 0, false, err
	}
	ext := strings.ToLower(filepath.Ext(filePath))
	switch ext {
	case ".jpg", ".jpeg":
		xmp := buildXMPPacket(sidecar)
		return embedJPEGXMP(filePath, xmp, tweet.CreatedAt)
	case ".png":
		xmp := buildXMPPacket(sidecar)
		return embedPNGXMP(filePath, xmp, tweet.CreatedAt)
	}
	return "", 0, false, nil
}

func writeSidecarJSON(path string, sidecar Sidecar) error {
	data, err := json.MarshalIndent(sidecar, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	tmpFile, err := os.CreateTemp(filepath.Dir(path), ".xdl-*.part")
	if err != nil {
		return err
	}
	tmp := tmpFile.Name()
	committed := false
	closed := false
	defer func() {
		if !closed {
			_ = tmpFile.Close()
		}
		if !committed {
			_ = os.Remove(tmp)
		}
	}()
	if _, err := tmpFile.Write(data); err != nil {
		return err
	}
	if err := tmpFile.Sync(); err != nil {
		return err
	}
	closed = true
	if err := tmpFile.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	committed = true
	if !sidecar.PublishedAt.IsZero() {
		_ = os.Chtimes(path, sidecar.PublishedAt, sidecar.PublishedAt)
	}
	return nil
}

func buildXMPPacket(s Sidecar) []byte {
	creator := strings.TrimSpace(s.AuthorName)
	if s.AuthorHandle != "" {
		if creator != "" {
			creator = fmt.Sprintf("%s (@%s)", creator, s.AuthorHandle)
		} else {
			creator = "@" + s.AuthorHandle
		}
	}
	desc := strings.TrimSpace(s.Text)
	if s.AltText != "" {
		if desc != "" {
			desc += "\n\nAlt: " + s.AltText
		} else {
			desc = s.AltText
		}
	}
	createDate := ""
	if !s.PublishedAt.IsZero() {
		createDate = s.PublishedAt.UTC().Format(time.RFC3339)
	}
	var b bytes.Buffer
	b.Grow(512 + len(creator) + len(desc))
	b.WriteString(`<?xpacket begin="" id="W5M0MpCehiHzreSzNTczkc9d"?>`)
	b.WriteString(`<x:xmpmeta xmlns:x="adobe:ns:meta/">`)
	b.WriteString(`<rdf:RDF xmlns:rdf="http://www.w3.org/1999/02/22-rdf-syntax-ns#">`)
	b.WriteString(`<rdf:Description rdf:about="" xmlns:dc="http://purl.org/dc/elements/1.1/" xmlns:xmp="http://ns.adobe.com/xap/1.0/">`)
	if creator != "" {
		b.WriteString(`<dc:creator><rdf:Seq><rdf:li>`)
		_ = xml.EscapeText(&b, []byte(creator))
		b.WriteString(`</rdf:li></rdf:Seq></dc:creator>`)
	}
	if desc != "" {
		b.WriteString(`<dc:description><rdf:Alt><rdf:li xml:lang="x-default">`)
		_ = xml.EscapeText(&b, []byte(desc))
		b.WriteString(`</rdf:li></rdf:Alt></dc:description>`)
	}
	if s.TweetURL != "" {
		b.WriteString(`<dc:source>`)
		_ = xml.EscapeText(&b, []byte(s.TweetURL))
		b.WriteString(`</dc:source>`)
	}
	if s.TweetID != "" {
		b.WriteString(`<dc:identifier>`)
		_ = xml.EscapeText(&b, []byte("x-tweet:"+s.TweetID))
		b.WriteString(`</dc:identifier>`)
	}
	if createDate != "" {
		b.WriteString(`<xmp:CreateDate>`)
		_ = xml.EscapeText(&b, []byte(createDate))
		b.WriteString(`</xmp:CreateDate>`)
	}
	b.WriteString(`<xmp:CreatorTool>open-Xdownload</xmp:CreatorTool>`)
	b.WriteString(`</rdf:Description></rdf:RDF></x:xmpmeta>`)
	b.WriteString(`<?xpacket end="w"?>`)
	return b.Bytes()
}

type hashCountWriter struct {
	w      io.Writer
	hasher hash.Hash
	size   int64
	err    error
}

func newHashCountWriter(w io.Writer) *hashCountWriter {
	return &hashCountWriter{w: w, hasher: sha256.New()}
}

func (hw *hashCountWriter) Write(p []byte) (int, error) {
	n, err := hw.w.Write(p)
	if n > 0 {
		hw.size += int64(n)
		_, _ = hw.hasher.Write(p[:n])
	}
	if err != nil && hw.err == nil {
		hw.err = err
	}
	return n, err
}

func (hw *hashCountWriter) WriteByte(b byte) error {
	_, err := hw.Write([]byte{b})
	return err
}

func (hw *hashCountWriter) WriteString(s string) (int, error) {
	return hw.Write([]byte(s))
}

func (hw *hashCountWriter) sum() (string, int64) {
	return hex.EncodeToString(hw.hasher.Sum(nil)), hw.size
}

const jpegXMPHeader = "http://ns.adobe.com/xap/1.0/\x00"

const xmpStreamBufSize = 64 * 1024

// embedJPEGXMP 在 JPEG SOI(FFD8)（及前导 APP0/JFIF 段）后流式插入或替换 XMP APP1 段（不重编码像素，完全无损，恒定内存）。
func embedJPEGXMP(filePath string, xmp []byte, modTime time.Time) (string, int64, bool, error) {
	payloadLen := len(jpegXMPHeader) + len(xmp)
	if payloadLen+2 > 0xFFFF {
		return "", 0, false, nil // 超出单 APP1 段 64KB 限制，跳过嵌入（JSON sidecar 已落盘）
	}
	src, err := os.Open(filePath)
	if err != nil {
		return "", 0, false, err
	}
	srcClosed := false
	defer func() {
		if !srcClosed {
			_ = src.Close()
		}
	}()

	if info, statErr := src.Stat(); statErr == nil {
		if modTime.IsZero() {
			modTime = info.ModTime()
		}
		if info.Size() < 4 {
			return "", 0, false, nil // 非标准 JPEG，跳过
		}
	}

	br := bufio.NewReaderSize(src, xmpStreamBufSize)
	var soi [2]byte
	if _, err := io.ReadFull(br, soi[:]); err != nil || soi[0] != 0xFF || soi[1] != 0xD8 {
		return "", 0, false, nil // 非标准 JPEG，跳过
	}
	if _, err := br.Peek(2); err != nil {
		return "", 0, false, nil
	}

	tmpFile, err := os.CreateTemp(filepath.Dir(filePath), ".xdl-*.part")
	if err != nil {
		return "", 0, false, err
	}
	tmp := tmpFile.Name()
	committed := false
	tmpClosed := false
	defer func() {
		if !tmpClosed {
			_ = tmpFile.Close()
		}
		if !committed {
			_ = os.Remove(tmp)
		}
	}()

	bw := bufio.NewWriterSize(tmpFile, xmpStreamBufSize)
	out := newHashCountWriter(bw)
	if _, err := out.Write(soi[:]); err != nil {
		return "", 0, false, err
	}

	xmpInserted := false
	writeXMP := func() error {
		if xmpInserted {
			return nil
		}
		var app1Hdr [4]byte
		app1Hdr[0], app1Hdr[1] = 0xFF, 0xE1
		binary.BigEndian.PutUint16(app1Hdr[2:4], uint16(payloadLen+2))
		if _, err := out.Write(app1Hdr[:]); err != nil {
			return err
		}
		if _, err := out.WriteString(jpegXMPHeader); err != nil {
			return err
		}
		if _, err := out.Write(xmp); err != nil {
			return err
		}
		xmpInserted = true
		return nil
	}

	var ffFill int
	flushFill := func() error {
		for ffFill > 0 {
			if err := out.WriteByte(0xFF); err != nil {
				return err
			}
			ffFill--
		}
		return nil
	}

	// 流式拷贝段：保留前导 APP0(JFIF) 段后再插入新 XMP APP1，并跳过已有旧 XMP APP1 段；
	// 填充 0xFF 字节缓冲到确认后续段保留后再写出。
	for {
		b, err := br.ReadByte()
		if err != nil {
			if errors.Is(err, io.EOF) {
				if err := writeXMP(); err != nil {
					return "", 0, false, err
				}
				break
			}
			return "", 0, false, err
		}
		if b != 0xFF {
			if err := writeXMP(); err != nil {
				return "", 0, false, err
			}
			if err := out.WriteByte(b); err != nil {
				return "", 0, false, err
			}
			if _, err := io.Copy(out, br); err != nil {
				return "", 0, false, err
			}
			break
		}
		marker, err := br.ReadByte()
		if err != nil {
			if errors.Is(err, io.EOF) {
				if err := writeXMP(); err != nil {
					return "", 0, false, err
				}
				if wErr := out.WriteByte(0xFF); wErr != nil {
					return "", 0, false, wErr
				}
				break
			}
			return "", 0, false, err
		}
		// 缓冲填充 0xFF 字节，等待确认后续 marker 是否保留。
		ffFill = 0
		eofAfterFill := false
		for marker == 0xFF {
			ffFill++
			marker, err = br.ReadByte()
			if err != nil {
				if errors.Is(err, io.EOF) {
					eofAfterFill = true
					break
				}
				return "", 0, false, err
			}
		}
		if eofAfterFill {
			if err := writeXMP(); err != nil {
				return "", 0, false, err
			}
			if err := flushFill(); err != nil {
				return "", 0, false, err
			}
			if wErr := out.WriteByte(0xFF); wErr != nil {
				return "", 0, false, wErr
			}
			break
		}
		// SOS(DA) / EOI(D9) 之后是熵编码图像数据，先确保 XMP 已写入再流式拷贝。
		if marker == 0xDA || marker == 0xD9 {
			if err := writeXMP(); err != nil {
				return "", 0, false, err
			}
			if err := flushFill(); err != nil {
				return "", 0, false, err
			}
			if _, err := out.Write([]byte{0xFF, marker}); err != nil {
				return "", 0, false, err
			}
			if _, err := io.Copy(out, br); err != nil {
				return "", 0, false, err
			}
			break
		}
		// 无长度参数的独立标记（RST0-7 / TEM）
		if marker == 0x01 || (marker >= 0xD0 && marker <= 0xD7) {
			if err := writeXMP(); err != nil {
				return "", 0, false, err
			}
			if err := flushFill(); err != nil {
				return "", 0, false, err
			}
			if _, err := out.Write([]byte{0xFF, marker}); err != nil {
				return "", 0, false, err
			}
			continue
		}
		var lenBuf [2]byte
		n, err := io.ReadFull(br, lenBuf[:])
		if err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				if err := writeXMP(); err != nil {
					return "", 0, false, err
				}
				if err := flushFill(); err != nil {
					return "", 0, false, err
				}
				if _, wErr := out.Write([]byte{0xFF, marker}); wErr != nil {
					return "", 0, false, wErr
				}
				if n > 0 {
					if _, wErr := out.Write(lenBuf[:n]); wErr != nil {
						return "", 0, false, wErr
					}
				}
				break
			}
			return "", 0, false, err
		}
		length := int(binary.BigEndian.Uint16(lenBuf[:]))
		if length < 2 {
			if err := writeXMP(); err != nil {
				return "", 0, false, err
			}
			if err := flushFill(); err != nil {
				return "", 0, false, err
			}
			if _, err := out.Write([]byte{0xFF, marker, lenBuf[0], lenBuf[1]}); err != nil {
				return "", 0, false, err
			}
			if _, err := io.Copy(out, br); err != nil {
				return "", 0, false, err
			}
			break
		}
		segPayloadLen := length - 2
		if marker == 0xE0 && !xmpInserted {
			// 保留前导 APP0 (JFIF/JFXX) 段在 XMP APP1 之前。
			if err := flushFill(); err != nil {
				return "", 0, false, err
			}
			if _, err := out.Write([]byte{0xFF, marker, lenBuf[0], lenBuf[1]}); err != nil {
				return "", 0, false, err
			}
			if _, err := io.CopyN(out, br, int64(segPayloadLen)); err != nil {
				if out.err != nil {
					return "", 0, false, out.err
				}
				if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
					break
				}
				return "", 0, false, err
			}
			continue
		}
		if marker == 0xE1 && segPayloadLen >= len(jpegXMPHeader) {
			// 仅 APP1 段需要识别并跳过旧 XMP（最大 64KB）
			segBuf := make([]byte, segPayloadLen)
			readN, readErr := io.ReadFull(br, segBuf)
			if readErr != nil {
				if errors.Is(readErr, io.EOF) || errors.Is(readErr, io.ErrUnexpectedEOF) {
					if err := writeXMP(); err != nil {
						return "", 0, false, err
					}
					if err := flushFill(); err != nil {
						return "", 0, false, err
					}
					if _, wErr := out.Write([]byte{0xFF, marker, lenBuf[0], lenBuf[1]}); wErr != nil {
						return "", 0, false, wErr
					}
					if readN > 0 {
						if _, wErr := out.Write(segBuf[:readN]); wErr != nil {
							return "", 0, false, wErr
						}
					}
					break
				}
				return "", 0, false, readErr
			}
			if string(segBuf[:len(jpegXMPHeader)]) == jpegXMPHeader {
				// 丢弃旧 XMP APP1 及其前导填充 0xFF。
				ffFill = 0
				if err := writeXMP(); err != nil {
					return "", 0, false, err
				}
				continue
			}
			if err := writeXMP(); err != nil {
				return "", 0, false, err
			}
			if err := flushFill(); err != nil {
				return "", 0, false, err
			}
			if _, err := out.Write([]byte{0xFF, marker, lenBuf[0], lenBuf[1]}); err != nil {
				return "", 0, false, err
			}
			if _, err := out.Write(segBuf); err != nil {
				return "", 0, false, err
			}
			continue
		}
		if err := writeXMP(); err != nil {
			return "", 0, false, err
		}
		if err := flushFill(); err != nil {
			return "", 0, false, err
		}
		if _, err := out.Write([]byte{0xFF, marker, lenBuf[0], lenBuf[1]}); err != nil {
			return "", 0, false, err
		}
		if _, err := io.CopyN(out, br, int64(segPayloadLen)); err != nil {
			if out.err != nil {
				return "", 0, false, out.err
			}
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				break
			}
			return "", 0, false, err
		}
	}

	if err := bw.Flush(); err != nil {
		return "", 0, false, err
	}
	if err := tmpFile.Sync(); err != nil {
		return "", 0, false, err
	}
	tmpClosed = true
	if err := tmpFile.Close(); err != nil {
		return "", 0, false, err
	}
	srcClosed = true
	_ = src.Close()
	if err := os.Rename(tmp, filePath); err != nil {
		return "", 0, false, err
	}
	committed = true
	if !modTime.IsZero() {
		_ = os.Chtimes(filePath, modTime, modTime)
	}
	hashHex, size := out.sum()
	return hashHex, size, true, nil
}

var pngSignature = []byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A}

const pngXMPKeyword = "XML:com.adobe.xmp"

// embedPNGXMP 在 PNG 的 IHDR 之后流式插入或替换标准 iTXt XMP chunk（完全无损，恒定内存）。
func embedPNGXMP(filePath string, xmp []byte, modTime time.Time) (string, int64, bool, error) {
	src, err := os.Open(filePath)
	if err != nil {
		return "", 0, false, err
	}
	srcClosed := false
	defer func() {
		if !srcClosed {
			_ = src.Close()
		}
	}()

	info, err := src.Stat()
	if err != nil {
		return "", 0, false, err
	}
	if modTime.IsZero() {
		modTime = info.ModTime()
	}
	fileSize := info.Size()
	if fileSize < 8 {
		return "", 0, false, nil
	}

	br := bufio.NewReaderSize(src, xmpStreamBufSize)
	var sig [8]byte
	if _, err := io.ReadFull(br, sig[:]); err != nil || !bytes.Equal(sig[:], pngSignature) {
		return "", 0, false, nil
	}

	// 构造 iTXt chunk data: keyword\0 + compressionFlag(0) + compressionMethod(0) + lang\0 + translated\0 + text
	var itxt bytes.Buffer
	itxt.WriteString(pngXMPKeyword)
	itxt.Write([]byte{0, 0, 0, 0, 0})
	itxt.Write(xmp)
	xmpChunk := buildPNGChunk("iTXt", itxt.Bytes())

	tmpFile, err := os.CreateTemp(filepath.Dir(filePath), ".xdl-*.part")
	if err != nil {
		return "", 0, false, err
	}
	tmp := tmpFile.Name()
	committed := false
	tmpClosed := false
	defer func() {
		if !tmpClosed {
			_ = tmpFile.Close()
		}
		if !committed {
			_ = os.Remove(tmp)
		}
	}()

	bw := bufio.NewWriterSize(tmpFile, xmpStreamBufSize)
	out := newHashCountWriter(bw)
	if _, err := out.Write(sig[:]); err != nil {
		return "", 0, false, err
	}

	xmpPrefix := []byte(pngXMPKeyword + "\x00")
	prefixBuf := make([]byte, len(xmpPrefix))
	var hdr [8]byte
	consumed := int64(8)
	inserted := false
	for consumed+12 <= fileSize {
		if _, err := io.ReadFull(br, hdr[:]); err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				break
			}
			return "", 0, false, err
		}
		length := int64(binary.BigEndian.Uint32(hdr[0:4]))
		if length < 0 || consumed+12+length > fileSize {
			return "", 0, false, nil // 文件结构异常，保持原文件不动
		}
		chunkType := string(hdr[4:8])
		if chunkType == "iTXt" && length >= int64(len(xmpPrefix)) {
			if _, err := io.ReadFull(br, prefixBuf); err != nil {
				if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
					return "", 0, false, nil
				}
				return "", 0, false, err
			}
			remaining := length - int64(len(xmpPrefix)) + 4 // 剩余数据 + 4 字节 CRC
			if bytes.Equal(prefixBuf, xmpPrefix) {
				if _, err := io.CopyN(io.Discard, br, remaining); err != nil {
					if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
						return "", 0, false, nil
					}
					return "", 0, false, err
				}
			} else {
				if _, err := out.Write(hdr[:]); err != nil {
					return "", 0, false, err
				}
				if _, err := out.Write(prefixBuf); err != nil {
					return "", 0, false, err
				}
				if _, err := io.CopyN(out, br, remaining); err != nil {
					if out.err != nil {
						return "", 0, false, out.err
					}
					if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
						return "", 0, false, nil
					}
					return "", 0, false, err
				}
			}
		} else {
			if _, err := out.Write(hdr[:]); err != nil {
				return "", 0, false, err
			}
			if _, err := io.CopyN(out, br, length+4); err != nil {
				if out.err != nil {
					return "", 0, false, out.err
				}
				if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
					return "", 0, false, nil
				}
				return "", 0, false, err
			}
		}
		consumed += 12 + length
		if chunkType == "IHDR" && !inserted {
			if _, err := out.Write(xmpChunk); err != nil {
				return "", 0, false, err
			}
			inserted = true
		}
		if chunkType == "IEND" {
			break
		}
	}
	if !inserted {
		return "", 0, false, nil
	}
	if err := bw.Flush(); err != nil {
		return "", 0, false, err
	}
	if err := tmpFile.Sync(); err != nil {
		return "", 0, false, err
	}
	tmpClosed = true
	if err := tmpFile.Close(); err != nil {
		return "", 0, false, err
	}
	srcClosed = true
	_ = src.Close()
	if err := os.Rename(tmp, filePath); err != nil {
		return "", 0, false, err
	}
	committed = true
	if !modTime.IsZero() {
		_ = os.Chtimes(filePath, modTime, modTime)
	}
	hashHex, size := out.sum()
	return hashHex, size, true, nil
}

func buildPNGChunk(chunkType string, data []byte) []byte {
	var buf bytes.Buffer
	var lenBytes [4]byte
	binary.BigEndian.PutUint32(lenBytes[:], uint32(len(data)))
	buf.Write(lenBytes[:])
	buf.WriteString(chunkType)
	buf.Write(data)
	crc := crc32.NewIEEE()
	_, _ = crc.Write([]byte(chunkType))
	_, _ = crc.Write(data)
	var crcBytes [4]byte
	binary.BigEndian.PutUint32(crcBytes[:], crc.Sum32())
	buf.Write(crcBytes[:])
	return buf.Bytes()
}
