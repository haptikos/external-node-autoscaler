# A private home for the karpenter-external image while it is tested from a
# working tree, before anything is pushed to the repository and CI publishes
# to GHCR. `make karpenter-image` builds and pushes here.
#
# Hub nodes need nothing extra to pull from it: the managed node group's role
# carries AWS's ECR pull policy, which covers every repository in this account.
resource "aws_ecr_repository" "karpenter_external" {
  name = "${var.cluster_name}/karpenter-external"

  # `make karpenter-image` pushes the same tag again on every build.
  image_tag_mutability = "MUTABLE"

  # So `terraform destroy` works while images are still in it.
  force_delete = true
}

output "karpenter_image_repository" {
  description = "ECR repository `make karpenter-image` pushes to and `make karpenter` installs from."
  value       = aws_ecr_repository.karpenter_external.repository_url
}
