# AWS's own Karpenter on the hub, next to external-node-autoscaler. Off by default:
# the hub does not need it. It is here to show the two running side by side,
# each renting only for the NodePools that name its own kind of NodeClass.
#
# This is what it needs from AWS; `make aws-karpenter` installs the chart.
variable "aws_karpenter" {
  description = <<-EOT
    Create what AWS's Karpenter needs on the hub: its controller role (through
    Pod Identity), a role for the nodes it would launch, and the interruption
    queue. Only for testing external-node-autoscaler beside it.
  EOT
  type        = bool
  default     = false
}

module "karpenter_aws" {
  count = var.aws_karpenter ? 1 : 0

  source  = "terraform-aws-modules/eks/aws//modules/karpenter"
  version = "~> 21.24"

  cluster_name = module.eks.cluster_name

  # Must match the namespace and service account `make aws-karpenter` uses.
  namespace                       = "kube-system"
  service_account                 = "karpenter"
  create_pod_identity_association = true

  # The controller's policy is larger than a standalone IAM policy may be
  # (6,144 characters); inline on the role the limit is 10,240.
  enable_inline_policy = true

  tags = local.tags
}

output "aws_karpenter_queue" {
  description = "Interruption queue of AWS's Karpenter; empty when aws_karpenter is off."
  value       = try(module.karpenter_aws[0].queue_name, "")
}
