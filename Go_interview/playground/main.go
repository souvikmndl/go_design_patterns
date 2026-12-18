package main

import (
	"context"
	"sync"
)

type User struct {
	ID   int
	Name string
}

type ProcessedUser struct {
	ID          int
	DisplayName string
}

func generateUsers(ctx context.Context, users []User) <-chan User {
	out := make(chan User)

	go func() {
		defer close(out)

		for _, user := range users {
			select {
			case <-ctx.Done():
				return
			case out <- user:
			}
		}
	}()

	return out
}

func transformUsers(ctx context.Context, in <-chan User, numWorkers int) <-chan ProcessedUser {
	out := make(chan ProcessedUser)

	var wg sync.WaitGroup
	wg.Add(numWorkers)

	for i := 0; i < numWorkers; i++ {
		go func() {
			defer wg.Done()

			for {
				select {}
			}
		}()
	}
}
