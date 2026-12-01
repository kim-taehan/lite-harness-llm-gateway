package admin

import (
	"bytes"
	"embed"
	"io/fs"
	"net/http"
	"path"
	"strings"
	"time"

	"llm-gateway/internal/core"
)

// 관리 화면(docs/webui.md). 빌드 단계 없는 HTML·CSS·ES 모듈이라 저장소의 파일을 그대로 실행 파일에 넣는다.
// 화면 전환은 주소의 # 뒤에서 하므로 서버는 파일만 내준다. 권한 검사는 화면이 부르는 API 가 한다

//go:embed all:webui
var embeddedWebUI embed.FS

const webUIPrefix = "/ui"

// webUIPolicy 는 화면이 이 서버의 파일·API 만 쓰게 한다. 사용자 데이터가 스크립트로 실행되는 일(XSS)의 피해를 줄인다
const webUIPolicy = "default-src 'self'; img-src 'self' data:; object-src 'none'; base-uri 'none'; frame-ancestors 'none'; form-action 'self'"

func webUIRoutes() []core.Route {
	assets, err := fs.Sub(embeddedWebUI, "webui")
	if err != nil {
		panic(err) // embed 경로는 컴파일 때 정해진다. 여기서 실패하면 코드가 틀린 것이다
	}
	public := core.Public()
	return []core.Route{
		// 상대 경로(app.css, js/…)가 맞게 풀리도록 끝에 / 를 붙인다. 이미 나간 초대 링크(/ui?invitation_id=…)의 값은 남긴다
		{Method: http.MethodGet, Path: webUIPrefix, Access: public, Handler: func(w http.ResponseWriter, r *http.Request) {
			target := webUIPrefix + "/"
			if r.URL.RawQuery != "" {
				target += "?" + r.URL.RawQuery
			}
			http.Redirect(w, r, target, http.StatusMovedPermanently)
		}},
		{Method: http.MethodGet, Path: webUIPrefix + "/{path...}", Access: public, Handler: func(w http.ResponseWriter, r *http.Request) {
			serveWebUI(w, r, assets, r.PathValue("path"))
		}},
	}
}

// serveWebUI 는 확장자가 있는 경로는 파일 그대로(없으면 404), 없는 경로는 index.html 로 답한다.
// 없는 스크립트에 index.html 로 답하면 브라우저가 HTML 을 스크립트로 읽으려다 실패하므로 404 를 준다.
// 파일 이름에 해시가 없으므로 늘 다시 확인하게 한다(배포하면 바로 바뀐다)
func serveWebUI(w http.ResponseWriter, r *http.Request, assets fs.FS, name string) {
	name = strings.Trim(path.Clean("/"+name), "/")
	if path.Ext(name) == "" {
		name = "index.html"
	}
	content, err := fs.ReadFile(assets, name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if name == "index.html" {
		w.Header().Set("Content-Security-Policy", webUIPolicy)
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Type", contentType(name))
	w.Header().Set("Cache-Control", "no-cache")
	http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(content))
}

// contentType 은 시스템 mime 표가 없는 환경(scratch 이미지)에서도 같은 값이 나오도록 화면이 쓰는 확장자를 직접 정한다
func contentType(name string) string {
	switch path.Ext(name) {
	case ".html":
		return "text/html; charset=utf-8"
	case ".js":
		return "text/javascript; charset=utf-8"
	case ".css":
		return "text/css; charset=utf-8"
	case ".json":
		return "application/json"
	case ".svg":
		return "image/svg+xml"
	}
	return "application/octet-stream"
}
