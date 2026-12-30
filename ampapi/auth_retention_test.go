package ampapi

import (
	"strings"
	"testing"
	"unsafe"
)

const (
	scriptToken = webPlayKidHeaderPrefix + "e30.test"
	scriptBuild = "1.2.3-external"
)

func testPlayerScript() string {
	return strings.Repeat(" ", 3386900) + `"` + scriptToken + `","` + scriptBuild + `"`
}

func TestWebPlayerFieldsDetachScript(t *testing.T) {
	script := testPlayerScript()
	token, build := webPlayerFields(script)
	if token != scriptToken || build != scriptBuild {
		t.Fatal("unexpected script fields")
	}
	for name, field := range map[string]string{"token": token, "build": build} {
		if unsafe.StringData(field) == unsafe.StringData(script[strings.Index(script, field):]) {
			t.Errorf("%s retains script backing store", name)
		}
	}
}
func BenchmarkWebPlayerFields(b *testing.B) {
	script := testPlayerScript()
	b.ReportAllocs()
	for b.Loop() {
		token, build := webPlayerFields(script)
		if token != scriptToken || build != scriptBuild {
			b.Fatal("unexpected script fields")
		}
	}
}
