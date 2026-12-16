resource "juju_jaas_model_placement" "development" {
  cloud   = "aws"
  region  = "eu-west-1"
  version = "4.1"
}

resource "juju_model" "development" {
  name              = "development"
  target_controller = juju_jaas_model_placement.development.controller_name

  cloud {
    name   = "aws"
    region = "eu-west-1"
  }
}
