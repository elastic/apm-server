terraform {
  required_providers {
    google = {
      source  = "hashicorp/google"
      version = "5.45.2"
    }
    null = {
      source  = "hashicorp/null"
      version = "3.3.2"
    }
    tls = {
      source  = "hashicorp/tls"
      version = "4.4.2"
    }
    remote = {
      source  = "tenstad/remote"
      version = ">=0.1.0"
    }
  }
}
