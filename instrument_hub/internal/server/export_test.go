package server

import "github.com/alwaysmy/instrumentHub/internal/hub"

// hubForTest 暴露被测的 Hub，供测试直接写事件（走真实的存储层）。
func (s *Server) hubForTest() *hub.Hub { return s.hub }
