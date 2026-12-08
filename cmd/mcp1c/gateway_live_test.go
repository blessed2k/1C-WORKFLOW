package main

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/blessed2k/1C-WORKFLOW/internal/gateway"
)

// TestGatewayLiveJWTPublication runs the gateway against a real 1C publication
// with accessTokenAuthentication. It needs:
//
//	MCP_1C_GATEWAY_IT_BASE  connector URL of the publication (.../hs/mcp-1c)
//	MCP_1C_GATEWAY_IT_KEY   file with the keyInformation string of default.vrd
//	MCP_1C_GATEWAY_IT_USER  1C user with token authentication switched on
//
// and optionally MCP_1C_GATEWAY_IT_USER_NO_TOKEN, a user without it, whom 1C
// must refuse. Issuer and audience are the gateway defaults.
func TestGatewayLiveJWTPublication(t *testing.T) {
	base, keyFile, user := os.Getenv("MCP_1C_GATEWAY_IT_BASE"), os.Getenv("MCP_1C_GATEWAY_IT_KEY"), os.Getenv("MCP_1C_GATEWAY_IT_USER")
	if base == "" || keyFile == "" || user == "" {
		t.Skip("MCP_1C_GATEWAY_IT_BASE, MCP_1C_GATEWAY_IT_KEY and MCP_1C_GATEWAY_IT_USER are not set")
	}
	key, err := gateway.LoadKeyFile(keyFile)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := gateway.NewSigner(key, gateway.DefaultIssuer, gateway.DefaultAudience, 2*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	users := map[string]string{"t-user": user}
	noToken := os.Getenv("MCP_1C_GATEWAY_IT_USER_NO_TOKEN")
	if noToken != "" {
		users["t-no-token"] = noToken
	}
	url := startGateway(t, base, signer, staticVerifier(users))

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	cs := connectGateway(t, ctx, url, "t-user")
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "get_configuration_info", Arguments: map[string]any{}})
	if err != nil {
		t.Fatalf("call as %s: %v", user, err)
	}
	if res.IsError {
		t.Fatalf("get_configuration_info as %s failed: %s", user, contentText(res))
	}
	t.Logf("as %s: %.200s", user, contentText(res))

	if noToken == "" {
		return
	}
	cs = connectGateway(t, ctx, url, "t-no-token")
	res, err = cs.CallTool(ctx, &mcp.CallToolParams{Name: "get_configuration_info", Arguments: map[string]any{}})
	if err != nil {
		t.Fatalf("call as %s: %v", noToken, err)
	}
	if !res.IsError {
		t.Fatalf("1C let in %s, who has no token authentication: %.200s", noToken, contentText(res))
	}
	if !strings.Contains(contentText(res), "Идентификация пользователя") {
		t.Errorf("refusal of %s does not say why: %.300s", noToken, contentText(res))
	}
}
