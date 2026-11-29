package main

import (
	"errors"
	"fmt"
	"io"
	"io/ioutil"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"text/tabwriter"
	"time"

	"github.com/ahmetb/go-cursor"
	"github.com/charmbracelet/glamour"
	"github.com/hackclub/jobs/polymer"
	"golang.org/x/crypto/ssh"
	terminal "golang.org/x/term"
)

func typewrite(w io.Writer, speed time.Duration, content string, intr <-chan struct{}) {
	chars := strings.Split(content, "")

	for _, c := range chars {
		if intr != nil {
			select {
			case <-intr:
				return
			default:
			}
		}
		fmt.Fprint(w, c)
		if intr != nil {
			select {
			case <-intr:
				return
			case <-time.After(speed):
			}
		} else {
			time.Sleep(speed)
		}
	}
}

func typewriteLines(w io.Writer, speed time.Duration, lines []string, intr <-chan struct{}) {
	for _, line := range lines {
		typewrite(w, speed, line, intr)
		if intr != nil {
			select {
			case <-intr:
				return
			default:
			}
		}
	}
}

type gistCache struct {
	Expiration time.Time
	Content    string
	Rendered   string
}

type GistService struct {
	files       [][]string
	cachedGists map[string]gistCache
}

func NewGistService(files [][]string) GistService {
	return GistService{
		files:       files,
		cachedGists: map[string]gistCache{},
	}
}

func (g GistService) FileNames() []string {
	fileNames := make([]string, g.Count())

	for i, f := range g.files {
		fileNames[i] = f[0]
	}

	return fileNames
}

func (g GistService) Count() int {
	return len(g.files)
}

// returns URL if file exists, empty string if not
func (g GistService) FileURL(fileName string) string {
	var url string

	for _, f := range g.files {
		if fileName == f[0] {
			url = f[1]
		}
	}

	return url
}

func (g GistService) FileExists(fileName string) bool {
	return g.FileURL(fileName) != ""
}

type GistServiceFileType int

const (
	GistServiceFileTypeGist GistServiceFileType = iota
	GistServiceFileTypeRepoFile
)

func (g GistService) urlType(fileURL string) (GistServiceFileType, error) {
	u, err := url.Parse(fileURL)
	if err != nil {
		return -1, err
	}

	if strings.HasPrefix(u.Host, "gist") {
		return GistServiceFileTypeGist, nil
	}

	if strings.Contains(u.Path, "/blob/") {
		return GistServiceFileTypeRepoFile, nil
	}

	return -1, errors.New("GistServiceFileType of fileURL not recognized")
}

func (g GistService) fetchRemoteGistContents(gistURL string) (string, error) {
	fileType, err := g.urlType(gistURL)
	if err != nil {
		return "", err
	}

	var rawGistURL string
	switch fileType {
	case GistServiceFileTypeGist:
		rawGistURL = gistURL + "/raw"
	case GistServiceFileTypeRepoFile:
		u, err := url.Parse(gistURL)
		if err != nil {
			return "", err
		}

		u.Path = strings.Replace(u.Path, "blob/", "", 1)

		u.Host = "raw.githubusercontent.com"

		rawGistURL = u.String()
	default:
		return "", errors.New("GistServiceFileType case not handled")
	}

	fmt.Println(rawGistURL)

	resp, err := http.Get(rawGistURL)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	body, err := ioutil.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}

	return string(body), nil
}

func (g GistService) FileContents(fileName string) (string, error) {
	gistURL := g.FileURL(fileName)
	if gistURL == "" {
		return "", errors.New("file " + fileName + " does not exist")
	}

	var cachedGist gistCache
	if cached, exists := g.cachedGists[fileName]; exists {
		cachedGist = cached
	}

	if time.Now().After(cachedGist.Expiration) {
		content, err := g.fetchRemoteGistContents(gistURL)
		if err != nil {
			return "", fmt.Errorf("error fetching remote gist: %v", err)
		}

		cachedGist.Content = content
		cachedGist.Expiration = time.Now().Add(5 * time.Minute)
	}

	g.cachedGists[fileName] = cachedGist

	return cachedGist.Content, nil
}

func (g GistService) FileRendered(fileName string, darkOrLight string) (string, error) {
	var cachedGist gistCache
	if cached, exists := g.cachedGists[fileName]; exists {
		cachedGist = cached
	}

	if darkOrLight != "light" && darkOrLight != "dark" && darkOrLight != "" {
		return "", errors.New("invalid style")
	}

	if darkOrLight == "" {
		darkOrLight = "dark"
	}

	// if possible, just return the prerendered stuff we have
	if time.Now().Before(cachedGist.Expiration) && cachedGist.Rendered != "" {
		return cachedGist.Rendered, nil
	}

	// else, do the whole shebang...

	raw, err := g.FileContents(fileName)
	if err != nil {
		return "", err
	}

	r, err := glamour.NewTermRenderer(
		glamour.WithStandardStyle(darkOrLight),
		glamour.WithWordWrap(int(polymer.GlobalTerminalWidth-3)), // 72 default width, (-3 for space for line numbers)
		glamour.WithBaseURL(g.FileURL(fileName)),
	)
	if err != nil {
		return "", err
	}

	rendered, err := r.Render(raw)
	if err != nil {
		return "", err
	}

	// custom formatting changes

	var content string
	lines := strings.Split(string(rendered), "\n")

	for i, l := range lines {
		// remove first and last two lines (which are blank)
		if i == 0 || i >= len(lines)-2 {
			continue
		}

		// add line numbers (and left pad them)
		content += fmt.Sprintf("%2v.", i) + l

		// add new lines where needed
		if i+1 < len(lines) {
			content += "\n"
		}
	}

	// change escaped \- to just - (for the signature at the end of the JDs)
	content = strings.ReplaceAll(content, `\-`, "-")

	cachedGist.Rendered = content

	g.cachedGists[fileName] = cachedGist

	return cachedGist.Rendered, nil
}

type ctrlCReader struct {
	io.Reader
	interrupt chan struct{}
	sawCtrlC  int32 // atomic
}

func (r *ctrlCReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if n > 0 {
		for i := 0; i < n; i++ {
			if p[i] == 3 { // ETX / Ctrl-C / SIGINT
				atomic.StoreInt32(&r.sawCtrlC, 1)
				select {
				case r.interrupt <- struct{}{}:
				default:
				}
			}
		}
	}
	return n, err
}

type readWriter struct {
	io.Reader
	io.Writer
}

func main() {
	var sshPort string

	envSshPort := os.Getenv("SSH_PORT")
	if envSshPort == "" {
		sshPort = ":9999"
	} else {
		sshPort = ":" + envSshPort
	}

	files := [][]string{
		{"README.md", "https://github.com/hackclub/jobs/blob/main/directory/README.md"},
	}

	gists := NewGistService(files)
	polymerClient := polymer.Client{}

	config := &ssh.ServerConfig{
		NoClientAuth: true,
	}

	// create /tmp if it doesn't exist
	if _, err := os.Stat("tmp/"); os.IsNotExist(err) {
		os.Mkdir("tmp/", os.ModeDir)
	}

	// add ed25519 key
	privateBytes25519, err := ioutil.ReadFile("tmp/id_ed25519")
	if err != nil {
		panic("Failed to open private key from disk. Try running `ssh-keygen -t ed25519` in tmp/ to create one.")
	}
	private25519, err := ssh.ParsePrivateKey(privateBytes25519)
	if err != nil {
		panic("Failed to parse ed25519 private key")
	}
	config.AddHostKey(private25519)

	// add rsa key
	privateBytesRSA, err := ioutil.ReadFile("tmp/id_rsa")
	if err != nil {
		panic("Failed to open private key from disk. Try running `ssh-keygen` in tmp/ to create one.")
	}
	privateRSA, err := ssh.ParsePrivateKey(privateBytesRSA)
	if err != nil {
		panic("Failed to parse rsa private key")
	}
	config.AddHostKey(privateRSA)

	listener, err := net.Listen("tcp", fmt.Sprintf("0.0.0.0%s", sshPort))
	if err != nil {
		panic("failed to listen for connection")
	}

	fmt.Println("SSH server running at 0.0.0.0" + sshPort)

	go serveWeb()

	for {
		nConn, err := listener.Accept()
		if err != nil {
			panic("failed to accept incoming connection")
		}

		go func() {
			// ssh handshake must be performed
			_, chans, reqs, err := ssh.NewServerConn(nConn, config)
			if err != nil {
				fmt.Println("failed to handshake with new client:", err)
				return
			}

			// ssh connections can make "requests" outside of the main tcp pipe
			// for the connection. receive and discard all of those.
			go ssh.DiscardRequests(reqs)

			for newChannel := range chans {
				if newChannel.ChannelType() != "session" {
					newChannel.Reject(ssh.UnknownChannelType, "unknown channel type")
					continue
				}

				channel, requests, err := newChannel.Accept()
				if err != nil {
					fmt.Println("could not accept channel:", err)
					return
				}

				go func(in <-chan *ssh.Request) {
					for req := range in {
						if req.Type == "shell" {
							req.Reply(true, nil)
						}
					}
				}(requests)

				go func() {
					defer channel.Close()

					connecting := []string{
						"\x1b[33m...connecting...\x1b[0m\r",
						"\x1b[35m...c..o..n..n..e..c..t..i..n..g...\x1b[0m\r",
					}

					connectingSpeed := 100

					for _, l := range connecting {
						for _, c := range strings.Split(l, "") {
							fmt.Fprint(channel, c)
							time.Sleep(time.Duration(connectingSpeed) * time.Millisecond)
						}

						connectingSpeed += 50
					}

					connected := []string{
						"\r\x1b[2m..........................................................\x1b[0m\n\r",
						"\n\r",
						"    \x1b[35m(ﾉ◕ヮ◕)ﾉ*:･ﾟ✧ ~*~ CONNECTED! ~*~ ✧ﾟ･: *ヽ(◕ヮ◕ヽ)\x1b[0m\n\r",
						"\n\r",
						"\x1b[2m..........................................................\x1b[0m\n\r",
						"\n\r",
						"\x1b[1mWELCOME TO THE HACK CLUB JOBS TERMINAL.\x1b[0m PLEASE TYPE `help` TO BEGIN.\n\r",
						"\n\r",
					}

					typewriteLines(channel, 25*time.Millisecond, connected, nil)

					intr := &ctrlCReader{
						Reader:    channel,
						interrupt: make(chan struct{}, 1),
					}
					rw := &readWriter{intr, channel}
					term := terminal.NewTerminal(rw, "\x1b[36m\\(•◡•)/ ~> \x1b[1m$\x1b[0m ")

					term.AutoCompleteCallback = func(line string, pos int, key rune) (newLine string, newPos int, ok bool) {
						// only autocomplete when they hit tab
						if key != '\t' {
							return newLine, newPos, ok
						}

						lineParts := strings.Split(line, " ")

						// only autocomplete if they're typing a file into cat
						if lineParts[0] != "cat" {
							return newLine, newPos, ok
						}

						var givenFile string
						if len(lineParts) > 1 {
							givenFile = lineParts[1]
						}

						files := gists.FileNames()
						fileMatches := []string{}

						jobs, err := polymerClient.ListJobs()
						if err == nil {
							for _, j := range jobs {
								files = append(files, j.Filename())
							}
						}

						for _, fileName := range files {
							if strings.HasPrefix(fileName, givenFile) {
								fileMatches = append(fileMatches, fileName)
							}
						}

						if len(fileMatches) > 1 {
							fmt.Fprintln(term, strings.Join(fileMatches, "\t")+"\n")
						} else if len(fileMatches) == 1 {
							newLine = strings.Join([]string{"cat", fileMatches[0]}, " ")
							newPos = len(newLine)
							ok = true
						}

						return newLine, newPos, ok
					}

					for {
						cmds := map[string]func([]string, <-chan struct{}){
							"help": func(args []string, intr <-chan struct{}) {
								fmt.Fprintln(term, "\x1b[1mHACK CLUB JOBS TERMINAL\x1b[0m \x1b[2mversion 1.0.1-release (x86_64)\x1b[0m"+`
These shell commands are defined internally. Type `+"`help`"+` to see this
list.
`)

								// use tabwriter to neatly format command help
								helpWriter := tabwriter.NewWriter(term, 8, 8, 0, '\t', 0)

								commands := [][]string{
									{"ls", "list contents of current directory"},
									{"cat [file] [dark or light]", "display contents of current file"},
									{"clear", "summon the  v o i d"},
									{"exit", "exit the terminal"},
								}

								for _, command := range commands {
									fmt.Fprintf(helpWriter, " %s\t%s\r\n", command[0], command[1])
								}
								helpWriter.Flush()

								fmt.Fprintln(term, "\npsst! try running `ls` to get started")
							},
							"ls": func(args []string, intr <-chan struct{}) {
								select {
								case <-intr:
									return
								default:
								}

								files := gists.FileNames()

								if jobs, err := polymerClient.ListJobs(); err == nil {
									for _, job := range jobs {
										files = append(files, job.Filename())
									}
								}

								for i, file := range files {
									if file == "README.md" {
										files[i] = "\x1b[1m" + file + "\x1b[0m"
									} else if strings.HasPrefix(file, "hired_") {
										files[i] = "\x1b[2m" + file + "\x1b[0m"
									}
								}

								fmt.Fprintln(term, "\x1b[1;2myou dust off the shelves and find the following files laying about...\x1b[0m\n\r")

								fmt.Fprintln(term, strings.Join(files, "\n"))
							},
							"clear": func(args []string, intr <-chan struct{}) {
								fmt.Fprint(term, "\x1b[H\x1b[2J")
							},
							"cat": func(args []string, intr <-chan struct{}) {
								select {
								case <-intr:
									return
								default:
								}

								if len(args) == 0 {
									fmt.Fprintln(term, "meow! please pass me a file! i can't do anything without one!")
									return
								}

								argFile := args[0]
								var darkOrLight string

								if len(args) > 1 {
									darkOrLight = args[1]
								}

								content := ""
								fileUrl := ""

								if gists.FileExists(argFile) {
									select {
									case <-intr:
										return
									default:
									}
									content, err = gists.FileRendered(argFile, darkOrLight)
									if err != nil {
										fmt.Println(err)
										fmt.Fprintln(term, "meow... i am having trouble accessing my brain (file retrieval error)")
										return
									}

									fileUrl = gists.FileURL(argFile)
								} else if job, err := polymerClient.FetchJob(strings.TrimSuffix(argFile, ".md")); err == nil {
									select {
									case <-intr:
										return
									default:
									}
									content, err = job.Render(darkOrLight)
									if err != nil {
										fmt.Println(err)
										fmt.Fprintln(term, "meow... i am having trouble accessing my brain (file retrieval error)")
										return
									}

									fileUrl = job.Url
								} else {
									fmt.Fprintln(term, "meow! i can't find the file", argFile)
									return
								}

								meowText := "  m e e o o o w !  "
								typewrite(term, 100*time.Millisecond, meowText, intr)

								// clear the meow
								fmt.Fprint(term, "\r"+strings.Repeat(" ", len(meowText))+"\r")

								contentLines := strings.Split(content, "\n")

								linesToShow := 14

								var exitMsg string

								if darkOrLight == "" || darkOrLight == "dark" {
									exitMsg += " ~ psst. you can switch to light mode with `cat [file] light` ~"
								} else {
									exitMsg += " ~ psst. you can switch to dark mode with `cat [file] dark` ~"
								}

								exitMsg += "\r\n\n easier to read this file online? " + fileUrl + " ~(˘▾˘~)"

								// if we don't need to page, print and exit
								if len(contentLines) <= linesToShow {
									fmt.Fprintln(term, content)
									fmt.Fprintln(term, exitMsg)
									return
								}

								// page!
								input := make(chan string, 1)
								finishedPrinting := false

								go func() {
									fmt.Println("ATTEMPTING TO PAGE")
									totalLines := len(contentLines)
									currentLine := 0

									// print the first n lines
									fmt.Fprintln(term, strings.Join(contentLines[currentLine:linesToShow], "\n"))

									currentLine += linesToShow

									for range input {
										nextCurrentLine := currentLine + linesToShow
										if nextCurrentLine > totalLines {
											nextCurrentLine = totalLines
										}

										fmt.Fprint(term, cursor.MoveUp(1))
										fmt.Fprintln(term, strings.Join(contentLines[currentLine:nextCurrentLine], "\n"))

										currentLine = nextCurrentLine

										if currentLine >= totalLines {
											finishedPrinting = true
											break
										}
									}
								}()

								for !finishedPrinting {
									line, err := term.ReadPassword("     ~(press enter to print more...)~")
									if err != nil {
										break
									}

									input <- line
								}

								fmt.Fprint(term, cursor.MoveUp(1))

								fmt.Fprintln(term, exitMsg)
							},
							"dog": func(args []string, intr <-chan struct{}) {
								typewrite(term, 75*time.Millisecond, "cats are much better.\n\r", intr)
							},
							"pwd": func(args []string, intr <-chan struct{}) {
								typewrite(term, 75*time.Millisecond, "you look up, you look down, you look all around. you are completely and utterly lost.\n\r", intr)
							},
							"cd": func(args []string, intr <-chan struct{}) {
								typewrite(term, 75*time.Millisecond, "what even IS a directory? this is the HACK CLUB JOBS TERMINAL. there are only jobs here.\r\n", intr)
							},
							"whoami": func(args []string, intr <-chan struct{}) {
								typewrite(term, 75*time.Millisecond, "who ARE you? why are we here? what IS this all about?\r\n", intr)
							},
							"exit": func(args []string, intr <-chan struct{}) {
								goodbye := []string{
									"\x1b[1;34mJOBS TERMINAL OUT. SEE YOU LATER!\x1b[0m\r\n",
									"CODE AT https://github.com/hackclub/jobs\r\n",
									"WANT TO TRY SOMETHING FUN? RUN $ ssh sshtron.zachlatta.com\r\n",
									"(~˘▾˘)~\n\n",
								}

								typewriteLines(term, 25*time.Millisecond, goodbye, intr)

								channel.Close()
							},
						}

						line, err := term.ReadLine()
						if err != nil {
							if atomic.LoadInt32(&intr.sawCtrlC) == 1 {
								atomic.StoreInt32(&intr.sawCtrlC, 0)
								continue
							}
							break
						}

						log.Println(nConn.RemoteAddr(), "ran command:", line)

						trimmedInput := strings.TrimSpace(line)

						inputElements := strings.Split(trimmedInput, " ")
						inputCmd := inputElements[0]
						inputArgs := inputElements[1:]

						if cmd, ok := cmds[inputCmd]; ok {
							fmt.Fprintln(term, "")
							cmd(inputArgs, intr.interrupt)
							fmt.Fprintln(term, "")
						} else if inputCmd != "" {
							fmt.Fprintln(term, "")
							fmt.Fprintln(term, inputCmd, `is not a known command.
p.s. this is a custom SSH server, with a custom shell, written in Go. open source at https://github.com/hackclub/jobs!`)
							fmt.Fprintln(term, "")
						}
					}
				}()
			}
		}()
	}
}
