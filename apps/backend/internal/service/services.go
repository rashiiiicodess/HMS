package service

import (
	"github.com/rashiiiicodess/Tasker/internal/lib/job"
	"github.com/rashiiiicodess/Tasker/internal/repository"
	"github.com/rashiiiicodess/Tasker/internal/server"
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
