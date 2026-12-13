variable "project" {
  type        = string
  description = "Short project identifier"
}

variable "environment" {
  type        = string
  description = "Deployment environment name"
}

locals {
  id = "${var.project}-${var.environment}"
}

output "id" {
  description = "Composite resource identifier"
  value       = local.id
}

output "tags" {
  description = "Standard resource tags"
  value = {
    Project     = var.project
    Environment = var.environment
    ManagedBy   = "terraform"
  }
}
