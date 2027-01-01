// 가짜 vLLM 을 따로 띄운다. 게이트웨이에 모델로 등록해 손으로 시험할 때 쓴다(모델 이름 mock-model):
//
//	go run ./internal/inference/vllmtest/serve -enable-prompt-tokens-details -enable-request-id-headers
package main

import (
	"flag"
	"log/slog"
	"net/http"
	"os"
	"time"

	"llm-gateway/internal/inference/vllmtest"
)

func main() {
	var opts vllmtest.Options
	listen := flag.String("listen", "127.0.0.1:8000", "수신 주소")
	flag.IntVar(&opts.MaxModelLen, "max-model-len", 4096, "문맥 길이(토큰)")
	flag.BoolVar(&opts.PromptTokensDetails, "enable-prompt-tokens-details", false, "캐시 토큰을 알린다")
	flag.BoolVar(&opts.RequestIDHeaders, "enable-request-id-headers", false, "X-Request-Id 를 돌려준다")
	flag.DurationVar(&opts.KeepAlive, "keep-alive", 0, "조용할 때 주석 줄을 보내는 간격")
	flag.DurationVar(&opts.FirstTokenDelay, "first-token-delay", 200*time.Millisecond, "첫 토큰까지의 시간")
	flag.BoolVar(&opts.Vision, "vision", false, "이미지를 보는 모델")
	flag.BoolVar(&opts.AutoToolChoice, "enable-auto-tool-choice", false, "도구를 주면 부른다")
	flag.BoolVar(&opts.ReasoningParser, "reasoning", false, "추론 모델")
	flag.Parse()

	slog.Info("가짜 vLLM", "listen", *listen, "model", vllmtest.Model)
	server := &http.Server{Addr: *listen, Handler: vllmtest.New(opts), ReadHeaderTimeout: 10 * time.Second}
	slog.Error("종료", "err", server.ListenAndServe())
	os.Exit(1)
}
