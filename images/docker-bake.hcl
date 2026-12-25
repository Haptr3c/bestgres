# Builds the extension images against the build stage of the database image, which
# makes them fit its headers, compiler and Ubuntu packages: make extension-images
variable "TAG" { default = "18" }

group "default" { targets = ["pgvector", "postgis"] }

# The database image itself, to test the extensions with
target "postgres" {
  context = "images/postgres"
  tags    = ["bestgres/postgres:${TAG}"]
}

target "postgres-build" {
  context = "images/postgres"
  target  = "postgres"
}

target "extension" {
  context  = "images/extensions"
  contexts = { postgres = "target:postgres-build" }
}

target "pgvector" {
  inherits = ["extension"]
  target   = "pgvector"
  tags     = ["bestgres/pgvector:${TAG}"]
}

target "postgis" {
  inherits = ["extension"]
  target   = "postgis"
  tags     = ["bestgres/postgis:${TAG}"]
}
