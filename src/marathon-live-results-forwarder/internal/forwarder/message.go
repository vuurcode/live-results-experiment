package forwarder

import (
	"bufio"
	"io"
	"strings"
)

// maxMessage is the longest message that is passed on, in bytes; the server refuses longer ones.
const maxMessage = 1024

// reader cuts the timing stream into messages. A message is UTF-8 text from "{" to "}"; what is between messages is
// dropped, as is a message that is too long. A "{" always starts a message, so that one that was cut short does not
// take the next one with it, which would also hide a rider message from strip.
type reader struct {
	r    *bufio.Reader
	long func() // told of each message that is left out for its length
}

// newReader reads the messages of r; count is told how many bytes came in, once per read of r.
func newReader(r io.Reader, count func(int), long func()) *reader {
	return &reader{r: bufio.NewReaderSize(&counter{r, count}, 4096), long: long}
}

type counter struct {
	r     io.Reader
	count func(int)
}

func (c *counter) Read(b []byte) (int, error) {
	n, err := c.r.Read(b)
	if n > 0 {
		c.count(n)
	}
	return n, err
}

func (r *reader) next() (string, error) {
	var msg []byte
	open := false
	for {
		b, err := r.r.ReadByte()
		if err != nil {
			return "", err
		}
		if !open {
			if b == '{' {
				open, msg = true, append(msg[:0], b)
			}
			continue
		}
		if b == '{' {
			msg = msg[:0]
		}
		msg = append(msg, b)
		switch {
		case b == '}':
			if s := strings.ToValidUTF8(string(msg), "?"); len(s) <= maxMessage {
				return s, nil
			}
			open = false
			r.long()
		case len(msg) >= maxMessage:
			open = false
			r.long()
		}
	}
}

// strip removes the member number of a rider message ({D,bib,display number,member number,name,sponsor}): it
// identifies a person and the dashboard has no use for it, so it does not leave this computer. Line breaks go too.
func strip(msg string) string {
	msg = strings.NewReplacer("\r", " ", "\n", " ", "\t", " ").Replace(msg)
	if !strings.HasPrefix(msg, "{D,") {
		return msg
	}
	parts := strings.Split(msg, ",")
	if len(parts) <= 3 {
		return msg
	}
	if len(parts) == 4 { // the member number is the last field of a message that was cut short
		parts[3] = "}"
	} else {
		parts[3] = ""
	}
	return strings.Join(parts, ",")
}
