provider "aws" {
  region = "us-east-1"
}

data "aws_availability_zones" "available" {
  state = "available"
}

# VPC
resource "aws_vpc" "warmpool_test" {
  cidr_block           = "10.1.0.0/16"
  enable_dns_hostnames = true
  enable_dns_support   = true

  tags = {
    Name = "warmpool-test-vpc"
  }
}

# Subnets
resource "aws_subnet" "warmpool_test" {
  count                   = 2
  vpc_id                  = aws_vpc.warmpool_test.id
  cidr_block              = "10.1.${count.index}.0/24"
  availability_zone       = data.aws_availability_zones.available.names[count.index]
  map_public_ip_on_launch = true

  tags = {
    Name = "warmpool-test-subnet-${count.index}"
  }
}

# Internet Gateway
resource "aws_internet_gateway" "warmpool_test" {
  vpc_id = aws_vpc.warmpool_test.id

  tags = {
    Name = "warmpool-test-igw"
  }
}

# Route Table
resource "aws_route_table" "warmpool_test" {
  vpc_id = aws_vpc.warmpool_test.id

  route {
    cidr_block = "0.0.0.0/0"
    gateway_id = aws_internet_gateway.warmpool_test.id
  }

  tags = {
    Name = "warmpool-test-rt"
  }
}

resource "aws_route_table_association" "warmpool_test" {
  count          = 2
  subnet_id      = aws_subnet.warmpool_test[count.index].id
  route_table_id = aws_route_table.warmpool_test.id
}

# IAM Role for EKS Cluster
resource "aws_iam_role" "warmpool_test_cluster" {
  name = "warmpool-test-cluster-role"

  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Action = "sts:AssumeRole"
      Effect = "Allow"
      Principal = {
        Service = "eks.amazonaws.com"
      }
    }]
  })
}

resource "aws_iam_role_policy_attachment" "warmpool_test_cluster_policy" {
  policy_arn = "arn:aws:iam::aws:policy/AmazonEKSClusterPolicy"
  role       = aws_iam_role.warmpool_test_cluster.name
}

# IAM Role for EKS Nodes
resource "aws_iam_role" "warmpool_test_node" {
  name = "warmpool-test-node-role"

  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Action = "sts:AssumeRole"
      Effect = "Allow"
      Principal = {
        Service = "ec2.amazonaws.com"
      }
    }]
  })
}

resource "aws_iam_role_policy_attachment" "warmpool_test_node_policy" {
  for_each = toset([
    "arn:aws:iam::aws:policy/AmazonEKSWorkerNodePolicy",
    "arn:aws:iam::aws:policy/AmazonEKS_CNI_Policy",
    "arn:aws:iam::aws:policy/AmazonEC2ContainerRegistryReadOnly"
  ])

  policy_arn = each.value
  role       = aws_iam_role.warmpool_test_node.name
}

# EKS Cluster
resource "aws_eks_cluster" "warmpool_test" {
  name     = "warmpool-test"
  role_arn = aws_iam_role.warmpool_test_cluster.arn
  version  = "1.34"

  vpc_config {
    subnet_ids = aws_subnet.warmpool_test[*].id
  }

  depends_on = [
    aws_iam_role_policy_attachment.warmpool_test_cluster_policy
  ]
}

# EKS Node Group
resource "aws_eks_node_group" "warmpool_test" {
  cluster_name    = aws_eks_cluster.warmpool_test.name
  node_group_name = "warmpool-test-nodes"
  node_role_arn   = aws_iam_role.warmpool_test_node.arn
  subnet_ids      = aws_subnet.warmpool_test[*].id
  instance_types  = ["t3.small"]

  scaling_config {
    desired_size = 1
    max_size     = 2
    min_size     = 1
  }

  depends_on = [
    aws_iam_role_policy_attachment.warmpool_test_node_policy
  ]
}

output "cluster_endpoint" {
  value = aws_eks_cluster.warmpool_test.endpoint
}

output "cluster_name" {
  value = aws_eks_cluster.warmpool_test.name
}
