terraform {
  required_version = ">= 1.10.0"
}

variable "environment" {
  type        = string
  description = "Target environment"
  default     = "dev"
}

module "label" {
  source      = "./modules/label"
  project     = "gonk"
  environment = var.environment
}

resource "terraform_data" "example" {
  input = module.label.tags
}

output "stack_id" {
  description = "Computed stack identifier"
  value       = module.label.id
}
