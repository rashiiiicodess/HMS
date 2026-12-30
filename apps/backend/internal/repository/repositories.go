package repository

import "github.com/rashiiiicodess/HMS/internal/server"

type Repositories struct{}

func NewRepositories(s *server.Server) *Repositories {
	return &Repositories{}
}
