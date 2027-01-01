/*
Copyright © 2021-2026 Daniele Rondina <geaaru@macaronios.org>

This program is free software: you can redistribute it and/or modify
it under the terms of the GNU General Public License as published by
the Free Software Foundation, either version 3 of the License, or
(at your option) any later version.

This program is distributed in the hope that it will be useful,
but WITHOUT ANY WARRANTY; without even the implied warranty of
MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
GNU General Public License for more details.

You should have received a copy of the GNU General Public License
along with this program. If not, see <http://www.gnu.org/licenses/>.
*/
package executor

import (
	"context"
	"io"
)

// contextReader stops the read of the source when the context is done.
type contextReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r *contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.reader.Read(p)
}

// ctxErr returns the error of the context of the task. The context is not
// defined when the Handle* methods are used directly.
func (t *TarFormers) ctxErr() error {
	if t.Ctx == nil || *t.Ctx == nil {
		return nil
	}
	return (*t.Ctx).Err()
}

func (t *TarFormers) ctxReader(r io.Reader) io.Reader {
	if t.Ctx == nil || *t.Ctx == nil {
		return r
	}
	return &contextReader{ctx: *t.Ctx, reader: r}
}
