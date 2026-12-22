# Popebot

<p align="center">
    <img src="popebot.png" alt="Logo" width="400" height="400">
</p>

## Overview
Popebot is a UCI compatible chess engine written entirely in Golang. This project is a work in progress and is not yet completed, but if you would like to do play it you can do so [here](https://lichess.org/@/popebot).

Note: If the bot is not online and you want to play it, send me a message!

## Board Representation

The board is represented using a Bitboard approach. Each square on the board is represented by a bit in a 64-bit unsigned integer. Two bitboards are used to represent the position for pieces of each color. Twelve bitboards represent different piece types and colors (pawn, knight, bishop, rook, queen, and king). These bitboards are encapsulated in a Position struct, allowing for quick and efficient access to manipulate game positions. This approach enables efficient move generation and minimizes memory usage within the application.

## Move Generation

Move generation is performed during initialization and stored for future lookup. The program iterates through each possible piece and square on the board, storing legal moves for each piece. For bishops, rooks, and queens, all possible moves for every possible occupancy are generated and stored in lookup tables. During search, the program checks if the moves for each piece and its current square are legal and adds them to a move list array for searching.

## Evaluation

Each piece is assigned a predefined score reflecting its value and importance in the game. To assess the positional strength of each piece, the program utilizes piece square tables. These tables assign a score to each square on the board for each piece type, categorized into middle game and end game tables. This allows the program to prioritize different strategies based on the game state.

## Search

The search algorithm is the core of the chessbot's decision-making process. The bot uses the negamax algorithm with alpha-beta pruning, along with the MVV/LVA (Most Valuable Victim/Least Valuable Attacker) heuristic.

Negamax is a variant of the minimax algorithm, using recursive tree traversal to explore all possible moves and evaluate every position. Unlike minimax, negamax does not switch between minimum and maximum scores; it seeks the best score on each turn. Alpha-beta pruning is used to reduce the number of nodes traversed by tracking alpha and beta values and pruning branches that will not affect the final result.

MVV/LVA prioritizes moves that capture the most valuable piece with the least valuable piece. This heuristic enhances alpha-beta pruning by sorting moves using the quicksort algorithm, significantly reducing the number of nodes searched in many positions.

Each search keeps its own killer/history tables, counts nodes, checks for cancellation every 1024 nodes, and never searches deeper than 64 plies from the root (check extensions and quiescence included).

## Running the UCI engine

```sh
go build -o popebot/popebot ./popebot   # same binary as before
./popebot/popebot                       # speaks UCI on stdin/stdout
```

Example session: `position startpos moves e2e4`, then `go depth 5` prints `bestmove ...`. `go` without `depth` searches to depth 6.

## HTTP API

This repository is also deployed as its own Vercel project and exposes one endpoint. It is a general-purpose API: any valid position can be sent, with either side to move. Clients use the HTTP API and do not need their own copy of the engine.

### `POST /api/move` (also `POST /move`)

```http
POST /api/move
Authorization: Bearer <POPEBOT_API_KEY>
Content-Type: application/json

{"fen":"rnbqkbnr/pppppppp/8/8/4P3/8/PPPP1PPP/RNBQKBNR b KQkq e3 0 1"}
```

```http
200 OK
Content-Type: application/json; charset=utf-8
Cache-Control: no-store

{"move":"e7e5"}
```

The move is in UCI long algebraic notation (`e7e8q` for a promotion). The body must be exactly `{"fen":"..."}`: the only field is `fen`, it must be a string, and the body can be at most 512 bytes. The engine validates the FEN strictly. It requires six fields separated by single spaces, one king per side, and possible material. Castling rights and the en passant square must be consistent with the board, and the side that is not to move must not be in check.

Every search uses depth 4, a 5,000,000-node budget and an 8-second deadline. The deadline also covers any time spent waiting for a free search slot. Each function instance runs at most 2 searches at a time. When both slots are busy, a request waits up to 1 second for a slot and otherwise gets `503`.

| Status | `error` | When |
| --- | --- | --- |
| 400 | `request body must be exactly {"fen":"<FEN string>"}` | malformed JSON, missing or extra fields, non-string `fen` |
| 400 | `invalid FEN: <reason>` | FEN rejected by the engine (the reason never echoes the input) |
| 401 | `unauthorized` | missing, malformed or wrong bearer token (`WWW-Authenticate: Bearer`) |
| 405 | `method not allowed; use POST` | any method other than POST (`Allow: POST`) |
| 413 | `request body too large` | body larger than 512 bytes |
| 415 | `Content-Type must be application/json` | other content types |
| 422 | `no legal moves: side to move is checkmated or stalemated` | game is over |
| 503 | `engine busy; retry shortly` | all search slots in use (`Retry-After: 1`) |
| 503 | `search limit exceeded for this position` | the search hit the node budget or the deadline |
| 503 | `request cancelled` | the client disconnected during the search |
| 503 | `service unavailable` | `POPEBOT_API_KEY` is not configured (fails closed) |
| 500 | `internal error` | engine failure (details are logged on the server only) |

Every response is JSON and is sent with `Cache-Control: no-store`.

### Security model

* **Server-to-server only.** `POPEBOT_API_KEY` is a shared secret. Keep it in the calling app's server-side environment, for example in a backend route that proxies to this API. Never put it in browser code. The API sends no CORS headers, so browsers cannot call it cross-origin.
* The key must be at least 32 bytes with no whitespace. Generate one with `openssl rand -hex 32`. If the key is missing or invalid, every request gets `503`, and the server logs the reason once without printing the key.
* The handler hashes both the received token and the stored key with SHA-256 and compares the hashes in constant time. It never logs the `Authorization` header, the token or the request body.
* No engine work runs for requests that fail the method, auth, content-type or body checks.
* The concurrency limit applies to each function instance. Vercel can run several instances at once, so total capacity grows with load. The bearer token is what keeps strangers from running searches.

### Deploying on Vercel (separate project)

1. Create a new Vercel project from this repository. Leave Framework Preset as **Other**, and leave the build command and output directory empty. Vercel builds `api/move.go` with its Go runtime, which is in beta, using the Go version from `go.mod`.
2. Under **Settings → Environment Variables**, add `POPEBOT_API_KEY` for Production (and Preview if you use it). Do not mark it as exposed to the client.
3. Deploy. `vercel.json` sets `maxDuration: 10` for the function and rewrites `/move` to `/api/move`. `.vercelignore` keeps perft data, tests and dev-only code out of the upload.
4. In the calling app's server environment, set the same key plus the API base URL, then call `POST https://<project>.vercel.app/api/move`.

Layout:

```
api/move.go              Vercel function (thin wrapper, package handler)
moveapi/                 net/http handler: auth, validation, limits (+ tests)
engine/                  the engine; single source of truth (+ tests)
popebot/main.go          UCI executable
cmd/popebot-api/main.go  local dev server for the API (not deployed)
```

### Local development and tests

```sh
go vet ./...
go test ./...                       # includes real depth-4 searches and the perft suite
go test -race ./engine ./moveapi    # concurrency checks
go test -short ./...                # skips the slowest depth-4 tests

# Run the API locally (same handler as on Vercel):
export POPEBOT_API_KEY="$(openssl rand -hex 32)"
go run ./cmd/popebot-api            # http://127.0.0.1:8080

curl -sS -X POST http://127.0.0.1:8080/api/move \
  -H "Authorization: Bearer $POPEBOT_API_KEY" \
  -H 'Content-Type: application/json' \
  --data '{"fen":"rnbqkbnr/pppppppp/8/8/4P3/8/PPPP1PPP/RNBQKBNR b KQkq e3 0 1"}'
```

If you have the Vercel CLI installed, `vercel dev` also works. Put `POPEBOT_API_KEY` in `.env.local` (git-ignored) first.
