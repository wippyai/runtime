// SPDX-License-Identifier: MPL-2.0

package text

import (
	"errors"
	"testing"

	lua "github.com/wippyai/go-lua"
	"github.com/wippyai/runtime/runtime/lua/engine/value"
)

type batchTestSplitter struct{}

func (batchTestSplitter) SplitText(s string) ([]string, error) {
	if s == "fail" {
		return nil, errors.New("fixture failure")
	}
	return []string{s}, nil
}

func TestBatchResults(t *testing.T) {
	for name, source := range map[string]string{
		"invalid": `
 local page = {content="valid"}
 for _,bad in ipairs({false, {}, {content=1}, {content="x",metadata=false}, {content="",metadata=1}}) do
   local rows,err = splitter:split_batch({page,bad})
   assert(rows==nil and err:kind()=="Invalid" and not err:retryable())
   assert(string.find(tostring(err),"page 2",1,true))
 end
 `,
		"shape": `
 local page={content="valid"}
 for _,pages in ipairs({{[2]=page},{first=page},{page,other=page},{page,nil,page},{page,[1000]=page}}) do
   local rows,err=splitter:split_batch(pages)
   assert(rows==nil and err:kind()=="Invalid")
 end
 `,
		"internal": `
 local rows,err=splitter:split_batch({{content="ok"},{content="fail"}})
 assert(rows==nil and err:kind()=="Internal" and not err:retryable())
 assert(string.find(tostring(err),"page 2",1,true))
 `,
		"valid": `
 local meta={id=1}
 local rows,err=splitter:split_batch({{content="first",metadata=meta},{content=""},{content="last"}})
 assert(err==nil and #rows==2 and rows[1].content=="first" and rows[1].metadata==meta)
 assert(rows[2].content=="last" and type(rows[2].metadata)=="table")
 local shortened = {{content="kept"}, {content="removed"}}
 shortened[2] = nil
 local one,short_err=splitter:split_batch(shortened)
 assert(short_err==nil and #one==1 and one[1].content=="kept")
 local empty,e=splitter:split_batch({})
 assert(e==nil and #empty==0)
 `,
	} {
		t.Run(name, func(t *testing.T) {
			l := lua.NewState()
			defer l.Close()
			Module.Build()
			value.PushTypedUserData(l, &Splitter{splitter: batchTestSplitter{}}, typeSplitter)
			l.SetGlobal("splitter", l.Get(-1))
			l.Pop(1)
			if err := l.DoString(source); err != nil {
				t.Fatal(err)
			}
		})
	}
}
