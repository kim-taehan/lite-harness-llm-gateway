package app

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// 코드 관례 검사(CLAUDE.md Go 관례). 편집 훅(.claude/hooks/guard_edit.py)과 같은 규칙이다.
// 훅은 Edit·Write 도구에만 걸리므로 셸로 쓴 파일도 go test·check.sh 에서 다시 막으려고 둔다

// bannedCalls 는 패키지 경로별로 쓰지 않는 이름과 그 이유다
var bannedCalls = map[string]map[string]string{
	"time": {"Sleep": "ctx 와 함께 select 로 기다린다"},
	"net/http": {
		"DefaultClient": "타임아웃을 정한 *http.Client 를 주입한다", "Get": "타임아웃을 정한 *http.Client 를 주입한다",
		"Post": "타임아웃을 정한 *http.Client 를 주입한다", "Head": "타임아웃을 정한 *http.Client 를 주입한다",
		"PostForm": "타임아웃을 정한 *http.Client 를 주입한다",
	},
	"fmt": {"Print": "log/slog 를 쓴다", "Println": "log/slog 를 쓴다", "Printf": "log/slog 를 쓴다"},
}

// 조립 지점에서만 쓰는 이름. 요청·작업의 ctx 를 넘겨야 클라이언트가 끊을 때 업스트림·DB 까지 취소된다
var assemblyOnlyCalls = map[string][]string{"context": {"Background", "TODO"}}

// privateHost 는 코드에 적어도 되는 주소다(폐쇄망: 런타임 외부 호출 0, 설계 10장). 훅의 PRIVATE_HOST 와 같다
var privateHost = regexp.MustCompile(`^(localhost|127\.|10\.|192\.168\.|172\.(1[6-9]|2\d|3[01])\.|0\.0\.0\.0|\[::1\]|[^/:]*\.(local|internal|svc|cluster\.local)(:|/|$))`)

var urlInString = regexp.MustCompile(`https?://([^\s"'` + "`" + `)]+)`)

func TestCodeConventions(t *testing.T) {
	root := repoRoot(t)
	for _, dir := range []string{"internal", "cmd"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			// 시험 도우미 패키지(이름이 test 로 끝나는 폴더, 예: core/dbtest)는 훅처럼 보지 않는다
			if d.IsDir() && strings.HasSuffix(d.Name(), "test") {
				return filepath.SkipDir
			}
			if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			rel, _ := filepath.Rel(root, path)
			checkConventions(t, path, rel)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

func checkConventions(t *testing.T, path, rel string) {
	t.Helper()
	file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]string{} // 파일 안 이름 → 패키지 경로
	for _, spec := range file.Imports {
		imp, _ := strconv.Unquote(spec.Path.Value)
		if imp == "log" {
			t.Errorf("%s: 표준 log 금지. log/slog 를 쓴다", rel)
		}
		name := imp[strings.LastIndex(imp, "/")+1:]
		if spec.Name != nil {
			name = spec.Name.Name
		}
		names[name] = imp
	}
	module := moduleOf(rel)
	ast.Inspect(file, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.SelectorExpr:
			pkg, ok := node.X.(*ast.Ident)
			if !ok {
				return true
			}
			imp := names[pkg.Name]
			if reason, banned := bannedCalls[imp][node.Sel.Name]; banned {
				t.Errorf("%s: %s.%s 금지. %s", rel, imp, node.Sel.Name, reason)
			}
			if module != "app" && module != "cmd" && slices.Contains(assemblyOnlyCalls[imp], node.Sel.Name) {
				t.Errorf("%s: %s.%s 는 조립 지점(internal/app, cmd)에서만 쓴다", rel, imp, node.Sel.Name)
			}
		case *ast.BasicLit:
			if node.Kind != token.STRING {
				return true
			}
			for _, m := range urlInString.FindAllStringSubmatch(node.Value, -1) {
				if !privateHost.MatchString(m[1]) {
					t.Errorf("%s: 외부 주소 %s 가 코드에 있다. 주소는 설정으로 받는다", rel, m[1])
				}
			}
		}
		return true
	})
}

var rowWrite = regexp.MustCompile(`(?i)\b(UPDATE\s+\w+\s+SET|DELETE\s+FROM|INSERT\s+INTO)\b`)
var sqlComment = regexp.MustCompile(`--[^\n]*`)

// 마이그레이션은 스키마만 바꾼다(설계 8.1). 행을 다시 쓰면 여러 대가 다른 시점에 올라올 때 결과가 갈린다
func TestMigrationsChangeSchemaOnly(t *testing.T) {
	dir := filepath.Join(repoRoot(t), "internal", "core", "migrations")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if rowWrite.Match(sqlComment.ReplaceAll(data, nil)) {
			t.Errorf("%s: 마이그레이션에서 행을 쓰지 않는다(INSERT·UPDATE·DELETE)", entry.Name())
		}
	}
}
