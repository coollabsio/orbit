// Copyright 2010 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// Package html is a fork of golang.org/x/net/html v0.62.0 (tokenizer and tree builder only) for the mail
// sanitizer, which must build the same tree as html5ever, the parser behind the sanitizer of Orbit 0.5.1.
//
// Changes from upstream, each marked "orbit:" in the code:
//   - no limit on the depth of the stack of open elements (upstream refuses more than 512; html5ever has no
//     limit, and refusing would show a deeply nested mail as empty);
//   - the attributes of formatting elements keep their source order (upstream sorts them to compare them);
//   - the special category and the default scope follow html5ever's tag sets (special: HTML elements only,
//     with isindex and without keygen; default scope: no MathML annotation-xml);
//   - a `th` start tag in a caption closes the caption, as the spec and html5ever say (upstream ignored it);
//   - a tag whose last attribute is a dropped duplicate with an unquoted value ending in `/` is not self-closing
//     (upstream compared with the last kept attribute);
//   - the newline after <pre>, <listing> and <textarea> is dropped only when it is the very next token, as html5ever does
//     (upstream dropped it from the first text in the element);
//   - character references in a CDATA section stay as they are (upstream decoded them);
//   - text in a table goes through the "in table text" insertion mode (upstream decided per text token), and a
//     doctype after the start and "</>" do not end that text;
//   - after "<" in escaped script data, anything but "/" or a letter goes back to the escaped state, as the spec
//     says (upstream went back to plain script data);
//   - the default scope check is a switch instead of a map lookup per open element (deeply nested mail made the
//     quadratic scope scans slow);
//   - Render and the node iterators are removed (the sanitizer has its own serializer).
package html
