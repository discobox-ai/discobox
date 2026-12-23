package services

import (
	"encoding/json"

	"github.com/go-faster/jx"

	serverapi "github.com/discobox-ai/discobox/api/gen"
	"github.com/discobox-ai/discobox/pkg/secretroute"
	"github.com/discobox-ai/discobox/server/internal/model"
)

// The API's secret route types and the model's (secretroute.Route), converted
// in one place. Nothing here normalizes: a route is normalized where it is
// written (model.NormalizeRoutes), which refuses one that is malformed.

// SecretRoutesToModel reads the routes a request body names.
func SecretRoutesToModel(in []serverapi.SecretRouteInput) []model.SecretRoute {
	out := make([]model.SecretRoute, 0, len(in))
	for _, route := range in {
		next := model.SecretRoute{Hosts: route.Hosts, Methods: route.Methods, Paths: route.Paths}
		if block, ok := route.Graphql.Get(); ok {
			next.GraphQL = &secretroute.GraphQL{Fields: block.Fields}
			for _, operation := range block.Operations {
				next.GraphQL.Operations = append(next.GraphQL.Operations, string(operation))
			}
		}
		if block, ok := route.Mcp.Get(); ok {
			next.MCP = &secretroute.MCP{Tools: block.Tools}
		}
		if block, ok := route.Body.Get(); ok {
			next.Body = &secretroute.Body{Places: block.Places}
		}
		if block, ok := route.SSH.Get(); ok {
			next.SSH = &secretroute.SSH{Ports: block.Ports}
		}
		if block, ok := route.Websocket.Get(); ok {
			next.WebSocket = webSocketToModel(block)
		}
		if block, ok := route.Git.Get(); ok {
			next.Git = &secretroute.Git{Operations: make([]string, 0, len(block.Operations))}
			for _, operation := range block.Operations {
				next.Git.Operations = append(next.Git.Operations, string(operation))
			}
		}
		out = append(out, next)
	}
	return out
}

// SecretRoutesFromModel is a route list as the API serves it.
func SecretRoutesFromModel(in []model.SecretRoute) []serverapi.SecretRoute {
	out := make([]serverapi.SecretRoute, 0, len(in))
	for _, route := range in {
		api := serverapi.SecretRoute{Hosts: route.Hosts, Methods: route.Methods, Paths: route.Paths}
		if api.Hosts == nil {
			api.Hosts = []string{}
		}
		if route.GraphQL != nil {
			block := serverapi.SecretRouteGraphQL{Fields: route.GraphQL.Fields}
			for _, operation := range route.GraphQL.Operations {
				block.Operations = append(block.Operations, serverapi.SecretRouteGraphQLOperationsItem(operation))
			}
			api.Graphql = serverapi.NewOptSecretRouteGraphQL(block)
		}
		if route.MCP != nil {
			api.Mcp = serverapi.NewOptSecretRouteMCP(serverapi.SecretRouteMCP{Tools: route.MCP.Tools})
		}
		if route.Body != nil {
			api.Body = serverapi.NewOptSecretRouteBody(serverapi.SecretRouteBody{Places: route.Body.Places})
		}
		if route.SSH != nil {
			api.SSH = serverapi.NewOptSecretRouteSSH(serverapi.SecretRouteSSH{Ports: route.SSH.Ports})
		}
		if route.WebSocket != nil {
			api.Websocket = serverapi.NewOptSecretRouteWebSocket(webSocketFromModel(route.WebSocket))
		}
		if route.Git != nil {
			block := serverapi.SecretRouteGit{Operations: make([]serverapi.SecretRouteGitOperationsItem, 0, len(route.Git.Operations))}
			for _, operation := range route.Git.Operations {
				block.Operations = append(block.Operations, serverapi.SecretRouteGitOperationsItem(operation))
			}
			api.Git = serverapi.NewOptSecretRouteGit(block)
		}

		out = append(out, api)
	}
	return out
}

// webSocketToModel reads a route's WebSocket block as the API carries it.
// A condition's value is kept as written; Normalize reads it exactly and
// refuses one that is not a JSON scalar.
func webSocketToModel(block serverapi.SecretRouteWebSocket) *secretroute.WebSocket {
	out := &secretroute.WebSocket{Places: make([]secretroute.MessagePlace, 0, len(block.Places))}
	for _, place := range block.Places {
		next := secretroute.MessagePlace{At: place.At}
		if when, ok := place.When.Get(); ok && len(when) > 0 {
			next.When = make(map[string]json.RawMessage, len(when))
			for name, value := range when {
				next.When[name] = json.RawMessage(value)
			}
		}
		out.Places = append(out.Places, next)
	}
	return out
}

// webSocketFromModel is a route's WebSocket block as the API serves it.
func webSocketFromModel(block *secretroute.WebSocket) serverapi.SecretRouteWebSocket {
	out := serverapi.SecretRouteWebSocket{Places: make([]serverapi.SecretRouteMessagePlace, 0, len(block.Places))}
	for _, place := range block.Places {
		next := serverapi.SecretRouteMessagePlace{At: place.At}
		if len(place.When) > 0 {
			when := make(serverapi.SecretRouteMessagePlaceWhen, len(place.When))
			for name, value := range place.When {
				when[name] = jx.Raw(value)
			}
			next.When = serverapi.NewOptSecretRouteMessagePlaceWhen(when)
		}
		out.Places = append(out.Places, next)
	}
	return out
}
