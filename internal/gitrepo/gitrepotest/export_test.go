package gitrepotest

import (
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

// HoldPushesPastStall makes o hand every push to git only once the stall
// StallRef set has ended, and a moment later, as a push whose client sent
// it in time reaches the origin's git late on a loaded machine. The channel
// it returns is closed when the first push reaches the origin.
func HoldPushesPastStall(o *Origin) <-chan struct{} {
	arrived := make(chan struct{})
	var once sync.Once
	o.mu.Lock()
	defer o.mu.Unlock()
	files := o.files
	o.files = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/git-receive-pack") {
			once.Do(func() { close(arrived) })
			for {
				if _, err := os.Stat(o.stallFile()); os.IsNotExist(err) {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			// Whatever Reject does right after it ended the stall, it has
			// done by now.
			time.Sleep(100 * time.Millisecond)
		}
		files.ServeHTTP(w, r)
	})
	return arrived
}
