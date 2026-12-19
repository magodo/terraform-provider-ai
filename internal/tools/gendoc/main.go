package main

import (
	"context"
	"log"
	"os"

	tffwdocs "github.com/magodo/terraform-plugin-framework-docs"
	"github.com/magodo/terraform-provider-ai/internal/provider"
)

func main() {
	ctx := context.Background()
	gen, err := tffwdocs.NewGenerator(ctx, provider.New("dev")())
	if err != nil {
		log.Fatal(err)
	}

	if err := gen.Lint(nil); err != nil {
		log.Fatal(err)
	}

	if err := os.MkdirAll("./docs", 0o755); err != nil {
		log.Fatal(err)
	}

	if err := gen.WriteAll(ctx, "./docs", nil); err != nil {
		log.Fatal(err)
	}
}
