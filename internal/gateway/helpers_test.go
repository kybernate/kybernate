package gateway

import (
	"io"
	"log/slog"

	"k8s.io/apimachinery/pkg/types"
)

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

var keyA = types.NamespacedName{Namespace: "ml", Name: "a"}
