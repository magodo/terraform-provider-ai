package main

import (
	"context"
	"log"

	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/magodo/terraform-provider-ai/internal/provider"
)

//go:generate go run ./internal/tools/gendoc

var version = "dev"

func main() {
	opts := providerserver.ServeOpts{
		Address:         "registry.terraform.io/magodo/ai",
		ProtocolVersion: 6,
	}
	if err := providerserver.Serve(context.Background(), provider.New(version), opts); err != nil {
		log.Fatal(err)
	}
}
