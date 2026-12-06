// Package lifecycle models the S3 bucket lifecycle document so a backend that
// stores the same rules in a different wire format (JSON instead of XML) can
// convert instead of forward raw bytes.
//
// The model is deliberately the intersection of what S3 clients send and what
// the providers actually implement. Decoding is strict: an element that has no
// equivalent on the target side is reported as an UnsupportedError instead of
// being dropped, because a silently narrowed rule keeps deleting objects after
// the operator believes it stopped.
package lifecycle

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"strconv"
)

// Policy is a whole bucket lifecycle configuration.
type Policy struct {
	Rules []Rule
}

// Rule is one lifecycle rule.
type Rule struct {
	ID                       string
	Status                   string // Enabled or Disabled
	Filter                   Filter
	Expiration               *Expiration
	Transitions              []Transition
	NoncurrentExpiration     *NoncurrentExpiration
	AbortIncompleteMultipart *AbortIncompleteMultipart
}

// Filter selects the objects a rule applies to.
type Filter struct {
	Prefix  string
	Tags    []Tag
	MinSize *int64
	MaxSize *int64
}

// Tag is an object tag condition.
type Tag struct {
	Key   string
	Value string
}

// Expiration deletes the current version of matching objects.
type Expiration struct {
	Days                      *int
	Date                      string
	ExpiredObjectDeleteMarker bool
}

// Transition moves matching objects to another storage class.
type Transition struct {
	Days         *int
	Date         string
	StorageClass string
}

// NoncurrentExpiration deletes noncurrent versions.
type NoncurrentExpiration struct {
	Days int
}

// AbortIncompleteMultipart removes unfinished multipart uploads.
type AbortIncompleteMultipart struct {
	Days int
}

// UnsupportedError reports a document element this backend cannot express.
type UnsupportedError struct {
	Element string
}

func (e *UnsupportedError) Error() string {
	return "the lifecycle element " + e.Element + " is not supported by this backend"
}

// IsUnsupported reports whether err is an UnsupportedError.
func IsUnsupported(err error) bool {
	var u *UnsupportedError
	return errors.As(err, &u)
}

// DecodeS3 parses an S3 lifecycle XML document.
func DecodeS3(data []byte) (*Policy, error) {
	root, err := parseTree(data)
	if err != nil {
		return nil, err
	}
	if root.name != "LifecycleConfiguration" {
		return nil, fmt.Errorf("unexpected root element %q", root.name)
	}
	p := &Policy{}
	for _, child := range root.kids {
		if child.name != "Rule" {
			return nil, &UnsupportedError{Element: child.name}
		}
		rule, err := decodeRule(child)
		if err != nil {
			return nil, err
		}
		p.Rules = append(p.Rules, rule)
	}
	return p, nil
}

// EncodeS3 renders a policy as an S3 lifecycle XML document.
func EncodeS3(p *Policy) []byte {
	out := s3Policy{Rules: make([]s3Rule, 0, len(p.Rules))}
	for _, r := range p.Rules {
		xr := s3Rule{ID: r.ID, Status: r.Status}
		if f := r.Filter; f.Prefix != "" || len(f.Tags) > 0 || f.MinSize != nil || f.MaxSize != nil {
			xr.Filter = &s3Filter{Prefix: f.Prefix, MinSize: f.MinSize, MaxSize: f.MaxSize}
			for _, t := range f.Tags {
				xr.Filter.Tags = append(xr.Filter.Tags, s3Tag(t))
			}
		}
		if e := r.Expiration; e != nil {
			xr.Expiration = &s3Expiration{Days: e.Days, Date: e.Date}
			if e.ExpiredObjectDeleteMarker {
				xr.Expiration.ExpiredObjectDeleteMarker = &trueValue
			}
		}
		for _, t := range r.Transitions {
			xr.Transitions = append(xr.Transitions, s3Transition(t))
		}
		if n := r.NoncurrentExpiration; n != nil {
			xr.NoncurrentExpiration = &s3Noncurrent{Days: n.Days}
		}
		if a := r.AbortIncompleteMultipart; a != nil {
			xr.Abort = &s3Abort{Days: a.Days}
		}
		out.Rules = append(out.Rules, xr)
	}
	data, err := xml.Marshal(out)
	if err != nil {
		// The output structs only carry strings and numbers, so marshalling
		// cannot fail; an empty body is better than a panic here.
		return nil
	}
	return append([]byte(xml.Header), data...)
}

var trueValue = true

func decodeRule(n *node) (Rule, error) {
	var r Rule
	for _, child := range n.kids {
		switch child.name {
		case "ID":
			r.ID = child.text
		case "Status":
			r.Status = child.text
		case "Prefix":
			r.Filter.Prefix = child.text
		case "Filter":
			filter, err := decodeFilter(child)
			if err != nil {
				return Rule{}, err
			}
			r.Filter = filter
		case "Expiration":
			exp, err := decodeExpiration(child)
			if err != nil {
				return Rule{}, err
			}
			r.Expiration = exp
		case "Transition":
			t, err := decodeTransition(child)
			if err != nil {
				return Rule{}, err
			}
			r.Transitions = append(r.Transitions, t)
		case "NoncurrentVersionExpiration":
			days, err := intChild(child, "NoncurrentDays")
			if err != nil {
				return Rule{}, err
			}
			r.NoncurrentExpiration = &NoncurrentExpiration{Days: days}
		case "AbortIncompleteMultipartUpload":
			days, err := intChild(child, "DaysAfterInitiation")
			if err != nil {
				return Rule{}, err
			}
			r.AbortIncompleteMultipart = &AbortIncompleteMultipart{Days: days}
		default:
			return Rule{}, &UnsupportedError{Element: "Rule/" + child.name}
		}
	}
	return r, nil
}

func decodeFilter(n *node) (Filter, error) {
	var f Filter
	for _, child := range n.kids {
		switch child.name {
		case "Prefix":
			f.Prefix = child.text
		case "Tag":
			tag, err := decodeTag(child)
			if err != nil {
				return Filter{}, err
			}
			f.Tags = append(f.Tags, tag)
		case "ObjectSizeGreaterThan":
			v, err := strconv.ParseInt(child.text, 10, 64)
			if err != nil {
				return Filter{}, fmt.Errorf("invalid ObjectSizeGreaterThan %q", child.text)
			}
			f.MinSize = &v
		case "ObjectSizeLessThan":
			v, err := strconv.ParseInt(child.text, 10, 64)
			if err != nil {
				return Filter{}, fmt.Errorf("invalid ObjectSizeLessThan %q", child.text)
			}
			f.MaxSize = &v
		case "And":
			for _, grand := range child.kids {
				switch grand.name {
				case "Prefix":
					f.Prefix = grand.text
				case "Tag":
					tag, err := decodeTag(grand)
					if err != nil {
						return Filter{}, err
					}
					f.Tags = append(f.Tags, tag)
				case "ObjectSizeGreaterThan":
					v, err := strconv.ParseInt(grand.text, 10, 64)
					if err != nil {
						return Filter{}, fmt.Errorf("invalid ObjectSizeGreaterThan %q", grand.text)
					}
					f.MinSize = &v
				case "ObjectSizeLessThan":
					v, err := strconv.ParseInt(grand.text, 10, 64)
					if err != nil {
						return Filter{}, fmt.Errorf("invalid ObjectSizeLessThan %q", grand.text)
					}
					f.MaxSize = &v
				default:
					return Filter{}, &UnsupportedError{Element: "Filter/And/" + grand.name}
				}
			}
		default:
			return Filter{}, &UnsupportedError{Element: "Filter/" + child.name}
		}
	}
	return f, nil
}

func decodeTag(n *node) (Tag, error) {
	var t Tag
	for _, child := range n.kids {
		switch child.name {
		case "Key":
			t.Key = child.text
		case "Value":
			t.Value = child.text
		default:
			return Tag{}, &UnsupportedError{Element: "Tag/" + child.name}
		}
	}
	return t, nil
}

func decodeExpiration(n *node) (*Expiration, error) {
	e := &Expiration{}
	for _, child := range n.kids {
		switch child.name {
		case "Days":
			days, err := strconv.Atoi(child.text)
			if err != nil {
				return nil, fmt.Errorf("invalid Expiration/Days %q", child.text)
			}
			e.Days = &days
		case "Date":
			e.Date = child.text
		case "ExpiredObjectDeleteMarker":
			e.ExpiredObjectDeleteMarker = child.text == "true"
		default:
			return nil, &UnsupportedError{Element: "Expiration/" + child.name}
		}
	}
	return e, nil
}

func decodeTransition(n *node) (Transition, error) {
	var t Transition
	for _, child := range n.kids {
		switch child.name {
		case "Days":
			days, err := strconv.Atoi(child.text)
			if err != nil {
				return Transition{}, fmt.Errorf("invalid Transition/Days %q", child.text)
			}
			t.Days = &days
		case "Date":
			t.Date = child.text
		case "StorageClass":
			t.StorageClass = child.text
		default:
			return Transition{}, &UnsupportedError{Element: "Transition/" + child.name}
		}
	}
	return t, nil
}

func intChild(n *node, name string) (int, error) {
	for _, child := range n.kids {
		if child.name != name {
			return 0, &UnsupportedError{Element: n.name + "/" + child.name}
		}
	}
	if len(n.kids) != 1 {
		return 0, fmt.Errorf("%s requires %s", n.name, name)
	}
	days, err := strconv.Atoi(n.kids[0].text)
	if err != nil {
		return 0, fmt.Errorf("invalid %s/%s %q", n.name, name, n.kids[0].text)
	}
	return days, nil
}

// node is a minimal XML tree used so unknown elements can be reported instead of
// being ignored by a struct decoder.
type node struct {
	name string
	text string
	kids []*node
}

func parseTree(data []byte) (*node, error) {
	dec := xml.NewDecoder(bytes.NewReader(data))
	var root *node
	var stack []*node
	for {
		token, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		switch t := token.(type) {
		case xml.StartElement:
			n := &node{name: t.Name.Local}
			if len(stack) == 0 {
				if root != nil {
					return nil, errors.New("multiple root elements in the lifecycle document")
				}
				root = n
			} else {
				parent := stack[len(stack)-1]
				parent.kids = append(parent.kids, n)
			}
			stack = append(stack, n)
		case xml.EndElement:
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
		case xml.CharData:
			if len(stack) > 0 {
				cur := stack[len(stack)-1]
				cur.text += string(t)
			}
		}
	}
	if root == nil {
		return nil, errors.New("empty lifecycle document")
	}
	return root, nil
}

type s3Policy struct {
	XMLName xml.Name `xml:"LifecycleConfiguration"`
	Xmlns   string   `xml:"xmlns,attr,omitempty"`
	Rules   []s3Rule `xml:"Rule"`
}

type s3Rule struct {
	ID                   string         `xml:"ID,omitempty"`
	Filter               *s3Filter      `xml:"Filter,omitempty"`
	Status               string         `xml:"Status,omitempty"`
	Expiration           *s3Expiration  `xml:"Expiration,omitempty"`
	Transitions          []s3Transition `xml:"Transition,omitempty"`
	NoncurrentExpiration *s3Noncurrent  `xml:"NoncurrentVersionExpiration,omitempty"`
	Abort                *s3Abort       `xml:"AbortIncompleteMultipartUpload,omitempty"`
}

type s3Filter struct {
	Prefix  string  `xml:"Prefix"`
	Tags    []s3Tag `xml:"Tag,omitempty"`
	MinSize *int64  `xml:"ObjectSizeGreaterThan,omitempty"`
	MaxSize *int64  `xml:"ObjectSizeLessThan,omitempty"`
}

type s3Tag struct {
	Key   string `xml:"Key"`
	Value string `xml:"Value"`
}

type s3Expiration struct {
	Days                      *int   `xml:"Days,omitempty"`
	Date                      string `xml:"Date,omitempty"`
	ExpiredObjectDeleteMarker *bool  `xml:"ExpiredObjectDeleteMarker,omitempty"`
}

type s3Transition struct {
	Days         *int   `xml:"Days,omitempty"`
	Date         string `xml:"Date,omitempty"`
	StorageClass string `xml:"StorageClass,omitempty"`
}

type s3Noncurrent struct {
	Days int `xml:"NoncurrentDays"`
}

type s3Abort struct {
	Days int `xml:"DaysAfterInitiation"`
}
