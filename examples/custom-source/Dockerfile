FROM pulumi/pulumi:3.279.0-nonroot@sha256:63b09baf7079465be048e3ee710782ef975c239a51072f5964ba249b233dbb56

# Clone the git repository
RUN git clone --depth 1 https://github.com/pulumi/examples.git /home/pulumi/examples

# Preinstall the plugins for the 'stack-readme-py' program
RUN pulumi install -C /home/pulumi/examples/stack-readme-py