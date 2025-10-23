# EFS filesystem for tenant PostgreSQL data persistence
resource "aws_efs_file_system" "warmpool_data" {
  creation_token = "warmpool-tenant-data"

  tags = {
    Name = "warmpool-tenant-data"
  }
}

# Mount targets in each subnet for EKS nodes
resource "aws_efs_mount_target" "warmpool_data" {
  for_each = toset(module.vpc.private_subnets)

  file_system_id  = aws_efs_file_system.warmpool_data.id
  subnet_id       = each.value
  security_groups = [aws_security_group.efs.id]
}

# Security group for EFS - allow NFS from EKS nodes
resource "aws_security_group" "efs" {
  name        = "warmpool-efs"
  description = "Allow NFS traffic from EKS nodes"
  vpc_id      = module.vpc.vpc_id

  ingress {
    description = "NFS from EKS nodes"
    from_port   = 2049
    to_port     = 2049
    protocol    = "tcp"
    cidr_blocks = [module.vpc.vpc_cidr_block]
  }

  egress {
    from_port   = 0
    to_port     = 0
    protocol    = "-1"
    cidr_blocks = ["0.0.0.0/0"]
  }

  tags = {
    Name = "warmpool-efs"
  }
}

# Output EFS filesystem ID for K8s StorageClass
output "efs_filesystem_id" {
  value = aws_efs_file_system.warmpool_data.id
}
