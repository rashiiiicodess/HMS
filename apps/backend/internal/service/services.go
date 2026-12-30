package service

import (
	"github.com/rashiiiicodess/HMS/internal/lib/job"
	"github.com/rashiiiicodess/HMS/internal/repository"
	"github.com/rashiiiicodess/HMS/internal/server"
)

type Services struct {
	Auth *AuthService
	Job  *job.JobService
}

func NewServices(s *server.Server, repos *repository.Repositories) (*Services, error) {
	authService := NewAuthService(s)

	return &Services{
		Job:  s.Job,
		Auth: authService,
	}, nil
}
