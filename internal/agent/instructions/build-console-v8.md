# Terminal interface of a Multidex app

Read this when the plan's `spec.interfaces` includes `cli`. The host writes the manifest console section (native, argument `--console`) from the plan; never write it yourself. Without `gui` the app has no page: ship no index.html and let `/` answer 404, but keep `/health`, the routes and the module API. To add or remove the terminal interface of an existing app use `projects.configure` with `answers:{"interfaces":"gui,cli"}`, `"gui"` or `"cli"`.

## How it starts

The user opens a terminal, runs `multidex-app --console`, selects the app in Library and presses Enter. Multidex starts the app when it is stopped and then runs the same program once more in that terminal, in the same directory, with `--console` added. The client gets `PORT` of the running server and `DEXUS_CONSOLE=1`.

- Look for `--console` before anything else. The client never listens on a port, never opens the app's database or files and starts no background work: the running server does all that.
- Every action goes to the server at `http://127.0.0.1:<PORT>/...` (no `/v1/<app-name>` prefix), through the routes the page uses. Do not repeat business logic in the client.
- `q` or the end of input ends the client with exit code 0, and the user is back in Multidex. A failed request is shown as one line, and the user can try again; it never ends the client.

## Screen

- Everything the user can do on the page is possible here too: the current state, every main action, its result and its error. Ask before anything is deleted.
- Read a line, act, draw again: this works in every terminal without a library. Keys without Enter and a full-screen layout need a terminal library of the stack with its lock files.
- Fit 80 columns and 24 rows, shorten long values, number the actions and always show how to leave. Write in the user's language, like the page. Use few colours and none when `NO_COLOR` is set.

## Declaration and report

With module API "1.1" you may add `"console":{"supported":true,"mode":"native","renderer":"pseudographic"}` to the api entry; it must agree with the plan. A server may also answer the read-only `GET /_dexus/console` probe described in build/server. You cannot open a terminal yourself: say that the terminal interface was not run, and tell the user to run `multidex-app --console`, choose the app in Library and press Enter.

## Minimal Go client

Call it first in `main`, before the server is created:
```go
func main() {
    for _, argument := range os.Args[1:] {
        if argument == "--console" {
            runConsole("http://127.0.0.1:" + os.Getenv("PORT"))
            return
        }
    }
    serve()
}

func runConsole(base string) {
    client, input := &http.Client{Timeout: 10 * time.Second}, bufio.NewScanner(os.Stdin)
    for {
        fmt.Print("\x1b[2J\x1b[H")
        fmt.Println("Notes")
        fmt.Println(request(client, "GET", base+"/api/notes", ""))
        fmt.Print("\n1 add   2 delete   q leave\n> ")
        if !input.Scan() || strings.TrimSpace(input.Text()) == "q" {
            return
        }
        // Ask for the values of the chosen action, call its route, show the answer.
    }
}

func request(client *http.Client, method, url, body string) string {
    call, _ := http.NewRequest(method, url, strings.NewReader(body))
    call.Header.Set("Content-Type", "application/json")
    answer, err := client.Do(call)
    if err != nil {
        return "The app does not answer: " + err.Error()
    }
    defer answer.Body.Close()
    text, _ := io.ReadAll(io.LimitReader(answer.Body, 1<<20))
    return string(text) // print the fields, not the JSON
}
```
Other stacks do the same with their own input: Node `readline/promises` and `fetch`, Python `input()` and `urllib.request`, Java `BufferedReader` and `HttpClient`, .NET `Console.ReadLine` and `HttpClient`, Rust and C++ standard input. PHP and container-only apps cannot have a terminal interface.
