FROM pulumi/pulumi:3.281.0-nonroot@sha256:6597b6c89fe07a21d0ed45d97f773f5169465f0caab6aec9b03901fce8f07d65

# Clone the git repository
RUN git clone --depth 1 https://github.com/pulumi/examples.git /home/pulumi/examples

# Preinstall the plugins for the 'stack-readme-py' program
RUN pulumi install -C /home/pulumi/examples/stack-readme-py