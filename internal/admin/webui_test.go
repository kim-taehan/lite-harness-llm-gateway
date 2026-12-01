package admin

import (
	"encoding/json"
	"io/fs"
	"maps"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// 자체 관리 화면: 서버는 파일만 내주고, 화면 규칙(한/영 사전, XSS 방지)은 파일을 읽어 본다

func webUIMux(t *testing.T) *http.ServeMux {
	t.Helper()
	mux := http.NewServeMux()
	for _, route := range webUIRoutes() {
		if !route.Access.IsPublic() {
			t.Errorf("%s 는 인증 없이 열려야 한다(로그인 화면도 이 파일이다)", route.Path)
		}
		mux.Handle(route.Pattern(), route.Handler)
	}
	return mux
}

func fetch(mux http.Handler, target string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, target, nil))
	return rec
}

func TestWebUI_ServesIndexForPagesAndFilesAsIs(t *testing.T) {
	mux := webUIMux(t)
	// /ui/onboarding 은 litellm 대시보드 시절 서버가 내준 초대 경로다. 화면으로 열리기만 하면 된다
	for _, target := range []string{"/ui/", "/ui/keys", "/ui/onboarding", "/ui/%2e%2e/index.html"} {
		rec := fetch(mux, target)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `<div id="app">`) {
			t.Errorf("%s = %d, index.html 이어야 한다", target, rec.Code)
		}
		if !strings.Contains(rec.Header().Get("Content-Security-Policy"), "default-src 'self'") {
			t.Errorf("%s: index.html 에 CSP 가 있어야 한다: %q", target, rec.Header().Get("Content-Security-Policy"))
		}
	}
	for target, contentType := range map[string]string{
		"/ui/js/main.js":        "text/javascript",
		"/ui/app.css":           "text/css",
		"/ui/i18n/ko.json":      "application/json",
		"/ui/favicon.svg":       "image/svg+xml",
		"/ui/js/pages/login.js": "text/javascript",
	} {
		rec := fetch(mux, target)
		if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Header().Get("Content-Type"), contentType) {
			t.Errorf("%s = %d %q, %s 여야 한다", target, rec.Code, rec.Header().Get("Content-Type"), contentType)
		}
		if rec.Header().Get("Cache-Control") != "no-cache" {
			t.Errorf("%s: 이름에 해시가 없으니 늘 다시 확인해야 한다: %q", target, rec.Header().Get("Cache-Control"))
		}
	}
	for _, target := range []string{"/ui/js/nope.js", "/ui/nope.html", "/ui/litellm-runtime-config.json"} {
		if rec := fetch(mux, target); rec.Code != http.StatusNotFound {
			t.Errorf("%s = %d, 없는 파일은 404 여야 한다(index.html 로 답하면 스크립트 자리에 HTML 이 간다)", target, rec.Code)
		}
	}
}

func TestWebUI_RedirectsToTrailingSlashKeepingQuery(t *testing.T) {
	// litellm 대시보드가 보낸 초대 링크 모양이다. 화면(main.js)이 이 값을 초대 화면으로 넘긴다
	rec := fetch(webUIMux(t), "/ui?invitation_id=abc")
	if rec.Code != http.StatusMovedPermanently || rec.Header().Get("Location") != "/ui/?invitation_id=abc" {
		t.Errorf("= %d %q, 상대 경로가 맞게 풀리도록 /ui/ 로 보내고 초대 링크 값은 남겨야 한다", rec.Code, rec.Header().Get("Location"))
	}
}

func webUIFiles(t *testing.T) fs.FS {
	t.Helper()
	assets, err := fs.Sub(embeddedWebUI, "webui")
	if err != nil {
		t.Fatal(err)
	}
	return assets
}

func dictionaryKeys(t *testing.T, assets fs.FS, name string) []string {
	t.Helper()
	data, err := fs.ReadFile(assets, name)
	if err != nil {
		t.Fatal(err)
	}
	var dict map[string]string
	if err := json.Unmarshal(data, &dict); err != nil {
		t.Fatalf("%s: 키와 글만 있는 JSON 이어야 한다: %v", name, err)
	}
	return slices.Sorted(maps.Keys(dict))
}

// 화면이 쓰는 t('키') 가 사전에 다 있고, 한/영 사전의 키가 같다(빠진 번역은 화면에 키가 그대로 보인다)
func TestWebUI_DictionariesMatchAndCoverUsedKeys(t *testing.T) {
	assets := webUIFiles(t)
	ko, en := dictionaryKeys(t, assets, "i18n/ko.json"), dictionaryKeys(t, assets, "i18n/en.json")
	if !slices.Equal(ko, en) {
		t.Errorf("ko.json 과 en.json 의 키가 다르다\n한국어만: %v\n영어만: %v", keysOnlyIn(ko, en), keysOnlyIn(en, ko))
	}
	used := regexp.MustCompile(`\bt\('([a-zA-Z0-9_.]+)'`)
	_ = fs.WalkDir(assets, "js", func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, _ := fs.ReadFile(assets, name)
		for _, match := range used.FindAllStringSubmatch(string(data), -1) {
			if !slices.Contains(ko, match[1]) {
				t.Errorf("%s: 사전에 없는 키 %q", name, match[1])
			}
		}
		return nil
	})
}

func keysOnlyIn(have, other []string) []string {
	var out []string
	for _, key := range have {
		if !slices.Contains(other, key) {
			out = append(out, key)
		}
	}
	return out
}

// 사용자 데이터를 HTML 로 해석하는 길(innerHTML 등)과 CSP 가 막는 style 속성을 쓰지 않는다. 화면은 ui.js 의 el() 로만 요소를 만든다
func TestWebUI_ScriptsDoNotParseHTMLOrUseInlineStyle(t *testing.T) {
	assets := webUIFiles(t)
	forbidden := regexp.MustCompile(`\.innerHTML|\.outerHTML|insertAdjacentHTML|document\.write|\beval\(|new Function\(|\bstyle:\s*'|setAttribute\('style'`)
	_ = fs.WalkDir(assets, ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(name, ".js") {
			return err
		}
		data, _ := fs.ReadFile(assets, name)
		for i, line := range strings.Split(string(data), "\n") {
			if trimmed := strings.TrimSpace(line); strings.HasPrefix(trimmed, "//") {
				continue
			}
			if found := forbidden.FindString(line); found != "" {
				t.Errorf("%s:%d: %q 금지(XSS·CSP). ui.js 의 el() 과 클래스를 쓴다", name, i+1, found)
			}
		}
		return nil
	})
}
