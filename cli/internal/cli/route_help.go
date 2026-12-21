package cli

import "github.com/discobox-ai/discobox/pkg/secretroute"

// routeHelp explains the route syntax, in the Long help of every command
// that takes --route. A host is exact: what lies beneath one is *.h, and help
// that says otherwise describes routes as they were before ADR 26-10-27-880.
const routeHelp = `A route is ` + secretroute.Syntax + `,
one per --route:

  METHODS   upper-case methods joined by commas (GET,HEAD); left out, any
  HOSTS     hosts joined by commas. A host is exact: *.example.com is every
            host beneath example.com but not example.com itself, and * alone
            is any host. A :port is dropped, so a host is every port of it
            to a request (an SSH route opens only its ssh=auth ports)
  PATHS     from the first /, several joined by ,/ (api.github.com/a/**,/b).
            A path is matched whole, a segment at a time and exactly: * is
            one segment, ** (last only) any number, so /repos/acme is that
            one path and /repos/acme/** it and everything beneath it. Case,
            trailing dots and spaces and a trailing / count, so /admin/**
            allows neither /Admin/x nor /admin./x, /a not /a/, and /a/ only
            /a/. A path other than /** allows no request whose path, sent or
            decoded, holds a character outside ASCII, a control character, a
            \, ?, #, space or other character a path carries only escaped, a
            ( letter ( such as (S(x)), an empty segment, or a segment of
            dots, spaces and + alone (. .. ... .+), or whose URL does not
            parse; a path naming a segment such a request would need, or a %
            escape, is refused. Left out, any path
  graphql=  the GraphQL operations allowed (query, mutation, subscription, or
            * for any), then optionally :FIELDS, the root fields they may
            select, each name allowed one trailing *
  mcp=      the MCP tools a tools/call may name, or * for any
  body=     places in a request body, joined by commas: JSON pointers into
            a JSON body (body=/api_key), or fields of a URL-encoded form
            body, each form:NAME (body=form:client_secret). The credential
            goes there, as the whole string or field value at one of them,
            and nowhere else: not in the headers, and not elsewhere in the
            body. A route without body= allows it in the headers and query,
            and at no body place
  ws=       places in the JSON messages a client sends on the WebSocket
            connection the route's request upgrades: a JSON array of
            {"at": POINTER, "when": {MEMBER: VALUE}}, quoted as one word.
            The credential goes there, as the whole string at the pointer,
            in a message whose top-level members hold every condition, and
            nowhere else. A route without ws=, * included, allows it in no
            message. The whole array is one JSON value
  ssh=auth  an SSH key's route: the pool signs in with the key, for you, to
            its hosts, then optionally :PORTS, the ports joined by commas
            (ssh=auth:22,443). Left out, port 22 alone. It takes hosts and
            nothing else
  git=      fetch, push, or fetch,push: the route matches only Git's
            smart-HTTP requests for a repository that PATHS names, without
            .git. github.com/acme/web git=fetch matches a clone or fetch of
            https://github.com/acme/web and of .../web.git, and nothing else
            on github.com, its API and web pages included. Left without
            PATHS, any repository on HOSTS. A route with git= names no
            METHODS. A pool fetches a discobox's source with the one binding
            whose routes allow that fetch through a git=fetch route

  '*'
  api.github.com
  'GET api.github.com/repos/*/*/pulls/**'
  'api.github.com/graphql graphql=mutation:createPullRequest'
  'POST api.github.com/repos/acme/web/pulls'
  'POST app.boxd.sh/api/v1/auth/token body=/api_key'
  'POST api.login.example.com/oauth2/get_token body=form:client_secret'
  'GET gateway.discord.gg,*.discord.gg ws=[{"at":"/d/token","when":{"op":2}},{"at":"/d/token","when":{"op":6}}]'
  'github.com ssh=auth'
  'ssh.github.com ssh=auth:443'
  'github.com/acme/web git=fetch'

Every credential placement and reading of the request must match a route in
each required list. A method-scoped route requires readable method overrides.`
