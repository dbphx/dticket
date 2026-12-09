package schemadump_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/migrations/schemadump"
)

func TestNormalizeStripsNoise(t *testing.T) {
	in := `--
-- PostgreSQL database dump
--
\restrict abc

SET statement_timeout = 0;
SET x;
SELECT pg_catalog.set_config('search_path', '', false);

-- Name: orders; Type: TABLE; Schema: commerce; Owner: -
CREATE TABLE commerce.orders (
    id uuid NOT NULL
);

ALTER DEFAULT PRIVILEGES FOR ROLE dticket IN SCHEMA commerce GRANT SELECT ON TABLES TO svc_commerce;

\unrestrict abc
`
	want := `CREATE TABLE commerce.orders (
    id uuid NOT NULL
);
ALTER DEFAULT PRIVILEGES IN SCHEMA commerce GRANT SELECT ON TABLES TO svc_commerce;
`
	require.Equal(t, want, schemadump.Normalize(in))
}
