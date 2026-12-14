FROM pulumi/pulumi:3.280.0-nonroot@sha256:d0b4251d23889f43d657ca51c2fb6d0bd8c7355775624fbdc3917c5b8f8ab6de

# Clone the git repository
RUN git clone --depth 1 https://github.com/pulumi/examples.git /home/pulumi/examples

# Preinstall the plugins for the 'stack-readme-py' program
RUN pulumi install -C /home/pulumi/examples/stack-readme-py